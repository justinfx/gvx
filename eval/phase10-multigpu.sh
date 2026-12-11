#!/usr/bin/env bash
# Phase 10: several NVIDIA GPUs inside gvx (nvproxy extension from gpu-ext).
#
# Runs eval/gpu/multigpucheck.py on the host and in gvx:
#   devices   every GPU visible, and CUDA_VISIBLE_DEVICES=1 selects one
#   p2p       peer access and device to device copies between each pair
#   nccl      NCCL all_reduce across all GPUs, one process per GPU
# Then concurrency: eval/gpu/torchcheck.py in two sandboxes at once, on two
# different GPUs and both on GPU 0, next to a single run for reference.
#
# Python setup is phase 9's: the caller's current environment (a python3 that
# imports torch with CUDA), MOUNT_ROOTS mounted read only with symlinks=host,
# --user=host. Or TORCH_IMAGE for an image's python.
#
# NCCL_TRACE=1 adds a traced NCCL run (see below). LOCAL_TMP, LOCAL_TORCH:
# the local-disk torch control.
#
# Optional env: CASES (default "systrap", plus "kvm" when /dev/kvm is usable),
# ABI_VERSION (default: the host driver), HOST_PYTHON (default python3),
# TORCH_IMAGE, TIMEOUT (seconds per run, default 900), GPU_BIN, LOCKDOWN
# (default true), GVX_GPU_ALLOW_LANDLOCK_V4 (default 1).
#
# Writes nothing outside a fresh directory under the tmp allocation, removed
# at exit.
#
# Output rows:
#   R case check rc ms
#       OK/FAIL lines of the check

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need IMAGE SAFE_TMP NO_WRITE_PREFIX
GVX=${GPU_BIN:-$EVAL_DIR/bin/rungvx-ext}
[ -x "$GVX" ] || { echo "FATAL: $GVX missing (run eval/build.sh)"; exit 1; }
export GVX_GPU_ALLOW_LANDLOCK_V4=${GVX_GPU_ALLOW_LANDLOCK_V4:-1}
LOCKDOWN=${LOCKDOWN:-true}
LK=(); [ "$LOCKDOWN" = true ] || LK=(-lockdown=false)
command -v nvidia-smi >/dev/null || { echo "FATAL: nvidia-smi not on PATH"; exit 1; }

if [ -z "${CASES:-}" ]; then
  CASES=systrap
  [ -r /dev/kvm ] && [ -w /dev/kvm ] && CASES="systrap kvm"
fi
# Empty ABI_VERSION lets rungvx match the host driver, as a user would run it.
# Set it to force an nvproxy ABI on a host whose exact driver is not supported.
ABI_VERSION=${ABI_VERSION:-}
ABI_ARGS=()
[ -n "$ABI_VERSION" ] && ABI_ARGS=(--gpu-driver-version="$ABI_VERSION")
TORCH_IMAGE=${TORCH_IMAGE:-}
HOST_PYTHON=${HOST_PYTHON:-python3}
TIMEOUT=${TIMEOUT:-900}

SAFE_REAL=$(realpath -e "$SAFE_TMP") || { echo "FATAL: $SAFE_TMP missing"; exit 1; }
case "$SAFE_REAL" in "$NO_WRITE_PREFIX"/*) echo "FATAL: SAFE_TMP resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
WD="$SAFE_REAL/p10-$(hostname -s)-$$"
case "$(realpath -m "$WD")" in "$SAFE_REAL"/*) ;; *) echo "FATAL: unsafe WD"; exit 1 ;; esac
mkdir "$WD" || exit 1
MAIN_PID=$BASHPID
trap '[ "$BASHPID" = "$MAIN_PID" ] && rm -rf -- "$WD"' EXIT

now_ms() { date +%s%3N; }

# timeout(1) puts each run in its own process group, so Ctrl-C does not reach
# the sandboxes. On INT or TERM send TERM to every descendant (timeout passes
# it on to its child) and wait for them before the EXIT trap removes WD.
descendants() { local c; for c in $(pgrep -P "$1"); do descendants "$c"; echo "$c"; done; }
stop_all() {
  trap - INT TERM
  local p; p=$(descendants "$MAIN_PID")
  [ -n "$p" ] && kill -TERM $p 2>/dev/null
  wait
  exit 130
}
trap stop_all INT TERM
show() { grep -E '^(OK|FAIL)|Error|error|Fatal|signal|Bus|^  File |^(Current thread|Thread 0x)' | grep -v '^gvx: warning:' | head -40 | cut -c1-240 | sed 's/^/    /'; }
r() {
  local c=$1 n=$2 s e o rc; shift 2
  s=$(now_ms); o=$(timeout "$TIMEOUT" "$@" </dev/null 2>&1); rc=$?; e=$(now_ms)
  printf 'R\t%s\t%s\t%s\t%s\n' "$c" "$n" "$rc" "$((e - s))"
  printf '%s\n' "$o" | show
}

NGPU=$(nvidia-smi -L | grep -c '^GPU ')
echo "image=${TORCH_IMAGE:-$IMAGE (host env)} cases=$CASES abi=${ABI_VERSION:-auto} gpus=$NGPU"
"$GVX" version </dev/null | head -1
[ -r "$EVAL_DIR/bin/GPU_EXT_COMMIT" ] && echo "gpu-ext=$(cat "$EVAL_DIR/bin/GPU_EXT_COMMIT")"
echo "kernel=$(uname -r) lockdown=$LOCKDOWN allow_v4=$GVX_GPU_ALLOW_LANDLOCK_V4"
nvidia-smi --query-gpu=index,name,driver_version,pci.bus_id --format=csv,noheader
nvidia-smi topo -m 2>&1 | sed 's/^/  topo: /'
[ "$NGPU" -ge 2 ] || echo "note: fewer than 2 GPUs, p2p, nccl and the two-GPU concurrency rows are skipped"

V=()
add_file() {
  [ -e "$2" ] || return 0
  V+=(-v "$(realpath -e "$2"):$1:ro")
}
add_file /usr/bin/nvidia-smi "$(command -v nvidia-smi)"
for lib in libcuda.so.1 libnvidia-ml.so.1 libnvidia-ptxjitcompiler.so.1 libnvidia-nvvm.so.4; do
  p=$(ldconfig -p | awk -v l="$lib" '$1 == l && /x86-64/ {print $NF; exit}')
  [ -n "$p" ] && add_file "/usr/lib/x86_64-linux-gnu/$lib" "$p"
done
cp "$EVAL_DIR/gpu/multigpucheck.py" "$EVAL_DIR/gpu/torchcheck.py" "$WD/"
V+=(-v "$WD/multigpucheck.py:/opt/multigpucheck.py:ro" -v "$WD/torchcheck.py:/opt/torchcheck.py:ro")

"$HOST_PYTHON" -c 'import torch,sys; sys.exit(0 if torch.cuda.is_available() else 1)' >/dev/null 2>&1 && HOST_OK=1 || HOST_OK=0

if [ -n "$TORCH_IMAGE" ]; then
  PYG=python
  IMG=$TORCH_IMAGE
  ENVM=()
else
  [ "$HOST_OK" = 1 ] || { echo "FATAL: set up a python3 with torch first, or set TORCH_IMAGE"; exit 1; }
  PYG=$(command -v "$HOST_PYTHON")
  IMG=$IMAGE
  read -r PREFIX TORCHDIR < <("$PYG" -c 'import sys,os,torch; print(os.path.realpath(sys.prefix), os.path.realpath(os.path.dirname(os.path.dirname(torch.__file__))))')
  read -r -a TOPS <<<"${MOUNT_ROOTS:-}"
  under() { local t; for t in "${TOPS[@]}"; do case "$1/" in "$t"/*) return 0 ;; esac; done; return 1; }
  for d in "$PREFIX" "$TORCHDIR" "$(dirname "$PYG")"; do under "$d" || TOPS+=("$d"); done
  ENVM=(--user=host)
  for t in "${TOPS[@]}"; do ENVM+=(--mount "type=bind,src=$t,dst=$t,readonly,symlinks=host"); done
  for v in PATH LD_LIBRARY_PATH PYTHONPATH PYTHONHOME VIRTUAL_ENV CONDA_PREFIX; do
    [ -n "${!v:-}" ] && ENVM+=(-e "$v=${!v}")
  done
  ENVM+=(-e HOME=/tmp -e "USER=${USER:-$(id -un)}" -e "LOGNAME=${LOGNAME:-$(id -un)}")
  echo "python=$PYG mounts: ${TOPS[*]}"
fi

# Local-disk control for the NCCL exit crash: a copy of the torch package
# directory on a local filesystem, put first on PYTHONPATH in the guest, so
# torch's .so files are mapped from local disk instead of NFS. Copied into
# LOCAL_TMP (default SAFE_TMP), which must not be NFS. LOCAL_TORCH=0 skips it.
LOCAL_PP=
if [ -z "$TORCH_IMAGE" ] && [ "${LOCAL_TORCH:-1}" = 1 ] && [ "$NGPU" -ge 2 ]; then
  LT=$(realpath -e "${LOCAL_TMP:-$SAFE_TMP}") || { echo "FATAL: LOCAL_TMP missing"; exit 1; }
  case "$LT/" in "$NO_WRITE_PREFIX"/*) echo "FATAL: LOCAL_TMP resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
  fst=$(stat -f -c %T "$LT")
  case "$fst" in
    nfs*|autofs|fuse*|cifs|smb*) echo "note: LOCAL_TMP is $fst, not local disk; set LOCAL_TMP to skip nfs (nccl_localtorch skipped)" ;;
    *)
      LD="$LT/p10local-$(hostname -s)-$$"
      case "$(realpath -m "$LD")" in "$LT"/*) ;; *) echo "FATAL: unsafe LD"; exit 1 ;; esac
      mkdir "$LD" || exit 1
      trap '[ "$BASHPID" = "$MAIN_PID" ] && rm -rf -- "$WD" "$LD"' EXIT
      s=$(now_ms)
      cp -a "$TORCHDIR" "$LD/site" || { echo "FATAL: copy of $TORCHDIR failed"; exit 1; }
      echo "local torch: $TORCHDIR -> $LD/site fs=$fst size=$(du -sh "$LD/site" | cut -f1) copy_ms=$(( $(now_ms) - s ))"
      LOCAL_PP="$LD/site${PYTHONPATH:+:$PYTHONPATH}"
      ;;
  esac
fi

# Host baseline.
if [ "$HOST_OK" = 1 ]; then
  r host devices "$HOST_PYTHON" "$WD/multigpucheck.py" devices
  r host devices_gpu1 env CUDA_VISIBLE_DEVICES=1 "$HOST_PYTHON" "$WD/multigpucheck.py" devices
  if [ "$NGPU" -ge 2 ]; then
    r host p2p "$HOST_PYTHON" "$WD/multigpucheck.py" p2p
    r host nccl "$HOST_PYTHON" "$WD/multigpucheck.py" nccl
  fi
fi

# gvx command for case $1 with extra run flags in the rest; prints nothing,
# sets G.
gvx_cmd() {
  local c=$1; shift
  G=("$GVX" run "${LK[@]}" --backend="$c" --gpus=all "${ABI_ARGS[@]}" "${ENVM[@]}" "${V[@]}" "$@" "$IMG")
}

# One sandbox in the background; output and timing to files under WD.
bg() { # tag cmd...
  local tag=$1; shift
  ( s=$(now_ms); timeout "$TIMEOUT" "$@" </dev/null >"$WD/$tag.out" 2>&1; echo "$? $(( $(now_ms) - s ))" >"$WD/$tag.rc" ) &
}
bg_report() { # case tag
  local rc ms
  read -r rc ms <"$WD/$2.rc"
  printf 'R\t%s\t%s\t%s\t%s\n' "$1" "$2" "$rc" "$ms"
  show <"$WD/$2.out"
}

for c in $CASES; do
  case $c in systrap|kvm) ;; *) echo "unknown case $c"; continue ;; esac
  gvx_cmd "$c"
  r "$c" devices "${G[@]}" "$PYG" /opt/multigpucheck.py devices
  gvx_cmd "$c" -e CUDA_VISIBLE_DEVICES=1
  r "$c" devices_gpu1 "${G[@]}" "$PYG" /opt/multigpucheck.py devices
  if [ "$NGPU" -ge 2 ]; then
    gvx_cmd "$c" -e NCCL_DEBUG=WARN
    r "$c" p2p "${G[@]}" "$PYG" /opt/multigpucheck.py p2p
    r "$c" nccl "${G[@]}" "$PYG" /opt/multigpucheck.py nccl
    # Same run with NCCL's /dev/shm transport off (ranks pass data through
    # host memory instead), to tell whether the exit-time SIGBUS comes from it.
    gvx_cmd "$c" -e NCCL_DEBUG=WARN -e NCCL_SHM_DISABLE=1
    r "$c" nccl_noshm "${G[@]}" "$PYG" /opt/multigpucheck.py nccl
    # Parent process never initializes CUDA before it spawns the workers.
    gvx_cmd "$c" -e NCCL_DEBUG=WARN -e "NCCL_WORLD=$NGPU"
    r "$c" nccl_nocudaparent "${G[@]}" "$PYG" /opt/multigpucheck.py nccl
    # NCCL_TRACE=1: one more NCCL run with the Sentry debug log and strace on,
    # gzipped to a file under SAFE_TMP that is kept after exit. Prints the log
    # lines that mention SIGBUS or a bus error, with a little context.
    if [ "${NCCL_TRACE:-0}" = 1 ]; then
      TR="$SAFE_REAL/p10-trace-$(hostname -s)-$$-$c.log.gz"
      gvx_cmd "$c" -e NCCL_DEBUG=WARN
      s=$(now_ms)
      ( GVX_DEBUG_LOG=2 GVX_STRACE=1 timeout "$TIMEOUT" "${G[@]}" "$PYG" /opt/multigpucheck.py nccl </dev/null 2>&1 | gzip -1 >"$TR" )
      printf 'R\t%s\t%s\t%s\t%s\n' "$c" nccl_trace "-" "$(( $(now_ms) - s ))"
      echo "    trace: $TR ($(du -h "$TR" | cut -f1))"
      zcat "$TR" | grep -n -i -B3 -A2 'SIGBUS\|BusError\|signal 7\|Bus error' | head -60 | cut -c1-300 | sed 's/^/    /'
    fi
    if [ -n "$LOCAL_PP" ]; then
      gvx_cmd "$c" -e NCCL_DEBUG=WARN -e "PYTHONPATH=$LOCAL_PP" --mount "type=bind,src=$LD,dst=$LD,readonly,symlinks=host"
      r "$c" nccl_localtorch "${G[@]}" "$PYG" /opt/multigpucheck.py nccl
    fi
  fi

  # Concurrency: a single run for reference, then two at once.
  gvx_cmd "$c" -e CUDA_VISIBLE_DEVICES=0
  r "$c" single_gpu0 "${G[@]}" "$PYG" /opt/torchcheck.py
  if [ "$NGPU" -ge 2 ]; then
    gvx_cmd "$c" -e CUDA_VISIBLE_DEVICES=0; G0=("${G[@]}")
    gvx_cmd "$c" -e CUDA_VISIBLE_DEVICES=1; G1=("${G[@]}")
    bg "$c-pair_gpu0" "${G0[@]}" "$PYG" /opt/torchcheck.py
    bg "$c-pair_gpu1" "${G1[@]}" "$PYG" /opt/torchcheck.py
    wait
    bg_report "$c" "$c-pair_gpu0"
    bg_report "$c" "$c-pair_gpu1"
  fi
  gvx_cmd "$c" -e CUDA_VISIBLE_DEVICES=0
  bg "$c-shared_a" "${G[@]}" "$PYG" /opt/torchcheck.py
  bg "$c-shared_b" "${G[@]}" "$PYG" /opt/torchcheck.py
  wait
  bg_report "$c" "$c-shared_a"
  bg_report "$c" "$c-shared_b"
done
