#!/usr/bin/env bash
# Phase 9: a small PyTorch workload on the GPU inside gvx (--gpus=all prototype).
#
# Runs eval/gpu/torchcheck.py (cuBLAS matmul, cuDNN conv, 50 training steps of
# a small CNN, 20k tiny kernel launches, pinned copies) in TORCH_IMAGE, which
# must ship torch with CUDA. The host driver's user-space files are mounted
# read only as in phase 8. Runs on the host too when HOST_PYTHON can import
# torch with CUDA.
#
# Optional env: CASES (default "systrap kvm"), ABI_VERSION (default
# 570.195.03), TORCH_IMAGE (default pytorch/pytorch:2.5.1-cuda12.4-cudnn9-runtime;
# set a pull-through cache path in site.env), HOST_PYTHON (default python3),
# TIMEOUT (seconds per run, default 900; the first run pulls a large image).
#
# Writes nothing outside a fresh directory under the tmp allocation, removed
# at exit.
#
# Output rows:
#   R case check rc ms result

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need SAFE_TMP NO_WRITE_PREFIX
GVX="$EVAL_DIR/bin/rungvx-gpu"
[ -x "$GVX" ] || { echo "FATAL: $GVX missing (run eval/build.sh)"; exit 1; }
command -v nvidia-smi >/dev/null || { echo "FATAL: nvidia-smi not on PATH"; exit 1; }

CASES=${CASES:-"systrap kvm"}
ABI_VERSION=${ABI_VERSION:-570.195.03}
TORCH_IMAGE=${TORCH_IMAGE:-pytorch/pytorch:2.5.1-cuda12.4-cudnn9-runtime}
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

echo "image=$TORCH_IMAGE cases=$CASES abi=$ABI_VERSION"
"$GVX" version </dev/null | head -1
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

if "$HOST_PYTHON" -c 'import torch,sys; sys.exit(0 if torch.cuda.is_available() else 1)' >/dev/null 2>&1; then
  r host torch "$HOST_PYTHON" "$WD/torchcheck.py"
else
  echo "host: $HOST_PYTHON has no torch with CUDA, skipping host baseline"
fi

for c in $CASES; do
  case $c in
    systrap|kvm) B=(--backend="$c") ;;
    *) echo "unknown case $c"; continue ;;
  esac
  G=("$GVX" run "${B[@]}" --gpus=all --gpu-driver-version="$ABI_VERSION" "${V[@]}" "$TORCH_IMAGE")
  # First run of the first case includes the image pull; run twice to see warm.
  r "$c" torch1 "${G[@]}" python /opt/torchcheck.py
  r "$c" torch2 "${G[@]}" python /opt/torchcheck.py
done
