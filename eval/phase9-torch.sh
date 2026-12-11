#!/usr/bin/env bash
# Phase 9: a small PyTorch workload on the GPU inside gvx (nvproxy extension from gpu-ext).
#
# Runs eval/gpu/torchcheck.py (cuBLAS matmul, cuDNN conv, 50 training steps of
# a small CNN, 20k tiny kernel launches, pinned copies) on the host and in gvx.
#
# Default: the caller's current environment. Set up a shell whose python3
# imports torch with CUDA, then run this script. The guest runs IMAGE as the
# host user, with MOUNT_ROOTS (plus the python prefix and torch directory if
# outside them) mounted read only with symlinks=host, and the caller's PATH,
# LD_LIBRARY_PATH, PYTHONPATH, PYTHONHOME, VIRTUAL_ENV and CONDA_PREFIX.
# With TORCH_IMAGE set, runs that image's python instead (no host env).
# The host driver's user-space files are mounted read only as in phase 8.
#
# Optional env: CASES (default "systrap kvm"), ABI_VERSION (default: the
# host driver), HOST_PYTHON (default python3), TORCH_IMAGE, TIMEOUT (seconds
# per run, default 900), GPU_BIN, LOCKDOWN (default true),
# GVX_GPU_ALLOW_LANDLOCK_V4 (default 1).
#
# Writes nothing outside a fresh directory under the tmp allocation, removed
# at exit.
#
# Output rows:
#   R case check rc ms result

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need IMAGE SAFE_TMP NO_WRITE_PREFIX
# GPU_BIN: bin/rungvx-ext (the gpu-ext extension, default) or bin/rungvx-gpu
# (the old in-core prototype on eval).
GVX=${GPU_BIN:-$EVAL_DIR/bin/rungvx-ext}
[ -x "$GVX" ] || { echo "FATAL: $GVX missing (run eval/build.sh)"; exit 1; }
# The extension refuses --gpus under lockdown below Landlock ABI v5 unless this
# is set; with v4 it runs with a warning. LOCKDOWN=false runs without lockdown.
export GVX_GPU_ALLOW_LANDLOCK_V4=${GVX_GPU_ALLOW_LANDLOCK_V4:-1}
LOCKDOWN=${LOCKDOWN:-true}
LK=(); [ "$LOCKDOWN" = true ] || LK=(-lockdown=false)
command -v nvidia-smi >/dev/null || { echo "FATAL: nvidia-smi not on PATH"; exit 1; }

CASES=${CASES:-"systrap kvm"}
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
WD="$SAFE_REAL/p9-$(hostname -s)-$$"
case "$(realpath -m "$WD")" in "$SAFE_REAL"/*) ;; *) echo "FATAL: unsafe WD"; exit 1 ;; esac
mkdir "$WD" || exit 1
MAIN_PID=$BASHPID
trap '[ "$BASHPID" = "$MAIN_PID" ] && rm -rf -- "$WD"' EXIT

now_ms() { date +%s%3N; }
# Full output, one row per line of it, so every step is visible.
r() {
  local c=$1 n=$2 s e o rc; shift 2
  s=$(now_ms); o=$(timeout "$TIMEOUT" "$@" </dev/null 2>&1); rc=$?; e=$(now_ms)
  printf 'R\t%s\t%s\t%s\t%s\n' "$c" "$n" "$rc" "$((e - s))"
  printf '%s\n' "$o" | grep -E '^(OK|FAIL)|Error|error' | head -20 | cut -c1-240 | sed 's/^/    /'
}

echo "image=${TORCH_IMAGE:-$IMAGE (host env)} cases=$CASES abi=${ABI_VERSION:-auto}"
"$GVX" version </dev/null | head -1
[ -r "$EVAL_DIR/bin/GPU_EXT_COMMIT" ] && echo "gpu-ext=$(cat "$EVAL_DIR/bin/GPU_EXT_COMMIT")"
echo "kernel=$(uname -r) landlock_lsm=$(cat /sys/kernel/security/lsm 2>/dev/null | tr , ' ' | grep -qw landlock && echo on || echo off) lockdown=$LOCKDOWN allow_v4=$GVX_GPU_ALLOW_LANDLOCK_V4"
nvidia-smi --query-gpu=name,driver_version,compute_cap --format=csv,noheader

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
cp "$EVAL_DIR/gpu/torchcheck.py" "$WD/torchcheck.py"
V+=(-v "$WD/torchcheck.py:/opt/torchcheck.py:ro")

HOST_OK=0
if "$HOST_PYTHON" -c 'import torch,sys; sys.exit(0 if torch.cuda.is_available() else 1)' >/dev/null 2>&1; then
  HOST_OK=1
  r host torch "$HOST_PYTHON" "$WD/torchcheck.py"
else
  echo "host: $HOST_PYTHON has no torch with CUDA"
fi

if [ -n "$TORCH_IMAGE" ]; then
  RUN=("$TORCH_IMAGE" python /opt/torchcheck.py)
  ENVM=()
else
  [ "$HOST_OK" = 1 ] || { echo "FATAL: set up a python3 with torch first, or set TORCH_IMAGE"; exit 1; }
  PY=$(command -v "$HOST_PYTHON")
  read -r PREFIX TORCHDIR < <("$PY" -c 'import sys,os,torch; print(os.path.realpath(sys.prefix), os.path.realpath(os.path.dirname(os.path.dirname(torch.__file__))))')
  echo "python=$PY prefix=$PREFIX torch=$TORCHDIR"
  read -r -a TOPS <<<"${MOUNT_ROOTS:-}"
  under() { local t; for t in "${TOPS[@]}"; do case "$1/" in "$t"/*) return 0 ;; esac; done; return 1; }
  for d in "$PREFIX" "$TORCHDIR" "$(dirname "$PY")"; do under "$d" || TOPS+=("$d"); done
  ENVM=(--user=host)
  for t in "${TOPS[@]}"; do ENVM+=(--mount "type=bind,src=$t,dst=$t,readonly,symlinks=host"); done
  for v in PATH LD_LIBRARY_PATH PYTHONPATH PYTHONHOME VIRTUAL_ENV CONDA_PREFIX; do
    [ -n "${!v:-}" ] && ENVM+=(-e "$v=${!v}")
  done
  ENVM+=(-e HOME=/tmp -e "USER=${USER:-$(id -un)}" -e "LOGNAME=${LOGNAME:-$(id -un)}")
  RUN=("$IMAGE" "$PY" /opt/torchcheck.py)
  echo "mounts: ${TOPS[*]}"
fi

for c in $CASES; do
  case $c in
    systrap|kvm) B=(--backend="$c") ;;
    *) echo "unknown case $c"; continue ;;
  esac
  G=("$GVX" run "${LK[@]}" "${B[@]}" --gpus=all "${ABI_ARGS[@]}" "${ENVM[@]}" "${V[@]}" "${RUN[@]}")
  # Run twice: the first includes cold loads (and an image pull with TORCH_IMAGE).
  r "$c" torch1 "${G[@]}"
  r "$c" torch2 "${G[@]}"
done
