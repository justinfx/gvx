#!/usr/bin/env bash
# Phase 8: NVIDIA GPU inside gvx through nvproxy (nvproxy extension from gpu-ext).
#
# The guest gets the host driver's user-space pieces as read-only file
# mounts at the same paths: nvidia-smi, libcuda.so.1, libnvidia-ml.so.1 and
# libnvidia-ptxjitcompiler.so.1 when present. eval/gpu/cudacheck.c is built
# on the host with cc (CUDA driver API through dlopen, no toolkit needed) and
# run on the host and in each case: init, a host->device->host round trip of
# MB megabytes, and a memset.
#
# Cases (CASES): "systrap" and "kvm", each with --gpu-driver-version
# ABI_VERSION when set. Plus "noabi": systrap without the override, to show
# whether the host driver version is accepted as is.
#
# Optional env: CASES (default "noabi systrap kvm"), ABI_VERSION (default: the
# host driver), MB (default 256), GPU_IMAGE (default IMAGE), GPU_BIN,
# LOCKDOWN (default true), GVX_GPU_ALLOW_LANDLOCK_V4 (default 1).
#
# Writes only in a fresh directory under the tmp allocation (the cudacheck
# binary), removed at exit.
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
command -v cc >/dev/null || { echo "FATAL: cc not on PATH"; exit 1; }

CASES=${CASES:-"noabi systrap kvm"}
# Empty ABI_VERSION lets rungvx match the host driver, as a user would run it.
# Set it to force an nvproxy ABI on a host whose exact driver is not supported.
ABI_VERSION=${ABI_VERSION:-}
ABI_ARGS=()
[ -n "$ABI_VERSION" ] && ABI_ARGS=(--gpu-driver-version="$ABI_VERSION")
MB=${MB:-256}
GPU_IMAGE=${GPU_IMAGE:-$IMAGE}

SAFE_REAL=$(realpath -e "$SAFE_TMP") || { echo "FATAL: $SAFE_TMP missing"; exit 1; }
case "$SAFE_REAL" in "$NO_WRITE_PREFIX"/*) echo "FATAL: SAFE_TMP resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
WD="$SAFE_REAL/p8-$(hostname -s)-$$"
case "$(realpath -m "$WD")" in "$SAFE_REAL"/*) ;; *) echo "FATAL: unsafe WD"; exit 1 ;; esac
mkdir "$WD" || exit 1
MAIN_PID=$BASHPID
trap '[ "$BASHPID" = "$MAIN_PID" ] && rm -rf -- "$WD"' EXIT

now_ms() { date +%s%3N; }
r() {
  local c=$1 n=$2 s e o rc; shift 2
  s=$(now_ms); o=$("$@" </dev/null 2>&1); rc=$?; e=$(now_ms)
  # The Landlock v4 warning is shown as warn=v4 so the row keeps the result.
  local w=""; case $o in *"gvx: warning: extension host devices under Landlock"*) w="warn=v4 " ;; esac
  o=$(printf '%s\n' "$o" | grep -v '^gvx: warning: extension host devices under Landlock')
  printf 'R\t%s\t%s\t%s\t%s\t%s\n' "$c" "$n" "$rc" "$((e - s))" "$w$(printf '%s' "$o" | tr '\n' ' ' | cut -c1-220)"
}

echo "image=$GPU_IMAGE cases=$CASES abi=${ABI_VERSION:-auto} mb=$MB"
"$GVX" version </dev/null | head -1
[ -r "$EVAL_DIR/bin/GPU_EXT_COMMIT" ] && echo "gpu-ext=$(cat "$EVAL_DIR/bin/GPU_EXT_COMMIT")"
echo "kernel=$(uname -r) landlock_lsm=$(cat /sys/kernel/security/lsm 2>/dev/null | tr , ' ' | grep -qw landlock && echo on || echo off) lockdown=$LOCKDOWN allow_v4=$GVX_GPU_ALLOW_LANDLOCK_V4"
nvidia-smi --query-gpu=name,driver_version,compute_cap --format=csv,noheader
ls -l /dev/nvidia* 2>&1 | sed 's/^/  host: /'

cc -O2 -o "$WD/cudacheck" "$EVAL_DIR/gpu/cudacheck.c" -ldl || { echo "FATAL: cudacheck build failed"; exit 1; }

# Driver user-space files: guest path (the name the loader asks for) and host
# file (realpath of it).
V=()
add_file() { # guest_path host_path
  [ -e "$2" ] || return 0
  V+=(-v "$(realpath -e "$2"):$1:ro")
  echo "  mount: $1 <- $(realpath -e "$2")"
}
add_file /usr/bin/nvidia-smi "$(command -v nvidia-smi)"
for lib in libcuda.so.1 libnvidia-ml.so.1 libnvidia-ptxjitcompiler.so.1 libnvidia-nvvm.so.4; do
  p=$(ldconfig -p | awk -v l="$lib" '$1 == l && /x86-64/ {print $NF; exit}')
  [ -n "$p" ] && add_file "/usr/lib/x86_64-linux-gnu/$lib" "$p"
done
V+=(-v "$WD/cudacheck:/opt/cudacheck:ro")

r host cudacheck "$WD/cudacheck" "$MB"
r host nvidia_smi nvidia-smi -L

GUEST='ls -l /dev/nvidia* 2>&1 | tr -s " " | cut -d" " -f1,5,6,10 | tr "\n" ";"; echo; cat /proc/driver/nvidia/version 2>&1 | head -1'

for c in $CASES; do
  case $c in
    noabi) B=(--backend=systrap); A=() ;;
    systrap|kvm) B=(--backend="$c"); A=("${ABI_ARGS[@]}") ;;
    *) echo "unknown case $c"; continue ;;
  esac
  G=("$GVX" run "${LK[@]}" "${B[@]}" --gpus=all "${A[@]}" "${V[@]}" "$GPU_IMAGE")
  r "$c" devs "${G[@]}" sh -c "$GUEST"
  r "$c" nvidia_smi "${G[@]}" nvidia-smi --query-gpu=name,driver_version,memory.total,utilization.gpu --format=csv,noheader
  r "$c" cudacheck "${G[@]}" /opt/cudacheck "$MB"
done

# Without --gpus the guest must see no NVIDIA devices.
r nogpu devs "$GVX" run "${LK[@]}" --backend=systrap "$GPU_IMAGE" sh -c 'ls /dev/nvidia* 2>&1 | head -1'
