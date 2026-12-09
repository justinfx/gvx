#!/usr/bin/env bash
# Phase 11: GPU-free reproduction of the exit-time SIGBUS seen in phase 10.
#
# Phase 10's NCCL runs end with "BusError: no such device" on an instruction
# fetch from a mapped library, in the parent and sometimes a worker. This
# checks whether that needs a GPU at all: several Python processes import torch
# (CPU only), do a little work and exit, inside gvx with no --gpus.
#
# Variants, each run REPS times:
#   single      one process imports torch and exits (control)
#   spawn       parent imports torch, starts NPROC spawn workers that import it
#   spawn_real  as spawn, with PYTHONPATH entries resolved to their real paths
#               (torch reached without going through host symlinks)
#   spawn_stdlib  as spawn, but no torch: workers import ctypes, ssl, sqlite3
#   image_stdlib  spawn_stdlib with the image's python3 and no host mounts
#   upstream_stdlib, upstream_image_stdlib  the same two with bin/rungvx-upstream
#               (unmodified upstream tag), plain read-only mounts
#
# Python setup is phase 9's: the caller's current environment, MOUNT_ROOTS
# mounted read only with symlinks=host, --user=host.
#
# Optional env: GVX (default bin/rungvx, not the KVM wrapper), BACKEND (default systrap),
# REPS (default 5), NPROC (default 3), HOST_PYTHON (default python3),
# TIMEOUT (seconds per run, default 300), GVX_DEBUG_LOG/GVX_STRACE are passed
# through when set.
#
# Writes nothing outside a fresh directory under the tmp allocation, removed
# at exit.
#
# Output rows:
#   R variant rep rc ms bus=<lines mentioning a bus error>
#   S variant runs=N crashed=M

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need IMAGE SAFE_TMP NO_WRITE_PREFIX
GVX=${GVX:-$EVAL_DIR/bin/rungvx}
BACKEND=${BACKEND:-systrap}
REPS=${REPS:-5}
NPROC=${NPROC:-3}
HOST_PYTHON=${HOST_PYTHON:-python3}
TIMEOUT=${TIMEOUT:-300}

SAFE_REAL=$(realpath -e "$SAFE_TMP") || { echo "FATAL: $SAFE_TMP missing"; exit 1; }
case "$SAFE_REAL" in "$NO_WRITE_PREFIX"/*) echo "FATAL: SAFE_TMP resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
WD="$SAFE_REAL/p11-$(hostname -s)-$$"
case "$(realpath -m "$WD")" in "$SAFE_REAL"/*) ;; *) echo "FATAL: unsafe WD"; exit 1 ;; esac
mkdir "$WD" || exit 1
MAIN_PID=$BASHPID
trap '[ "$BASHPID" = "$MAIN_PID" ] && rm -rf -- "$WD"' EXIT
descendants() { local c; for c in $(pgrep -P "$1"); do descendants "$c"; echo "$c"; done; }
stop_all() {
  trap - INT TERM
  local p; p=$(descendants "$MAIN_PID")
  [ -n "$p" ] && kill -TERM $p 2>/dev/null
  wait
  exit 130
}
trap stop_all INT TERM
now_ms() { date +%s%3N; }

cat >"$WD/spawncheck.py" <<'EOF'
import faulthandler, os, sys
faulthandler.enable(all_threads=True)

def work(kind):
    if kind == "torch":
        import torch
        torch.set_num_threads(1)
        x = torch.randn(256, 256)
        (x @ x).sum().item()
    else:
        import ctypes, ssl, sqlite3, json, decimal
        sqlite3.connect(":memory:").execute("select 1").fetchall()

def worker(kind):
    faulthandler.enable(all_threads=True)
    work(kind)

def main():
    mode, kind, n = sys.argv[1], sys.argv[2], int(sys.argv[3])
    work(kind)
    if mode == "spawn":
        import multiprocessing as mp
        ctx = mp.get_context("spawn")
        ps = [ctx.Process(target=worker, args=(kind,)) for _ in range(n)]
        for p in ps:
            p.start()
        for p in ps:
            p.join(120)
        print("OK workers exitcodes=" + ",".join(str(p.exitcode) for p in ps), flush=True)
    if kind == "torch":
        import torch
        print("OK torch_from " + os.path.dirname(os.path.dirname(torch.__file__)), flush=True)
    print("OK end", flush=True)

if __name__ == "__main__":
    main()
EOF

"$HOST_PYTHON" -c 'import torch' >/dev/null 2>&1 || { echo "FATAL: $HOST_PYTHON cannot import torch"; exit 1; }
PYG=$(command -v "$HOST_PYTHON")
read -r PREFIX TORCHDIR < <("$PYG" -c 'import sys,os,torch; print(os.path.realpath(sys.prefix), os.path.realpath(os.path.dirname(os.path.dirname(torch.__file__))))')
read -r -a TOPS <<<"${MOUNT_ROOTS:-}"
under() { local t; for t in "${TOPS[@]}"; do case "$1/" in "$t"/*) return 0 ;; esac; done; return 1; }
for d in "$PREFIX" "$TORCHDIR" "$(dirname "$PYG")"; do under "$d" || TOPS+=("$d"); done
ENVM=(--user=host)
for t in "${TOPS[@]}"; do ENVM+=(--mount "type=bind,src=$t,dst=$t,readonly,symlinks=host"); done
for v in PATH LD_LIBRARY_PATH PYTHONPATH PYTHONHOME VIRTUAL_ENV CONDA_PREFIX; do
  [ -n "${!v:-}" ] && ENVM+=(-e "$v=${!v}")
done
ENVM+=(-e HOME=/tmp -e "USER=${USER:-$(id -un)}" -e "LOGNAME=${LOGNAME:-$(id -un)}" -e OMP_NUM_THREADS=1)

# PYTHONPATH with every entry resolved to its real path, torch's dir first.
REALPP=$TORCHDIR
IFS=: read -r -a PPS <<<"${PYTHONPATH:-}"
for p in "${PPS[@]}"; do [ -n "$p" ] && REALPP="$REALPP:$(realpath -m "$p")"; done

"$GVX" version </dev/null | head -1
echo "kernel=$(uname -r) backend=$BACKEND reps=$REPS nproc=$NPROC"
echo "python=$PYG torch_real=$TORCHDIR mounts: ${TOPS[*]}"

CHECK=(-v "$WD/spawncheck.py:/opt/spawncheck.py:ro")
run_variant() { # name extra-env-args... -- py-args...
  local name=$1; shift
  local extra=() i rc s ms out crashed=0
  while [ "$1" != -- ]; do extra+=("$1"); shift; done; shift
  for i in $(seq 1 "$REPS"); do
    s=$(now_ms)
    out=$(timeout "$TIMEOUT" "$RUN_GVX" run --backend="$BACKEND" "${RUN_ENVM[@]}" "${extra[@]}" "${CHECK[@]}" "$IMAGE" \
      "$RUN_PY" /opt/spawncheck.py "$@" </dev/null 2>&1)
    rc=$?; ms=$(( $(now_ms) - s ))
    [ "$rc" = 0 ] || crashed=$((crashed + 1))
    printf 'R\t%s\t%s\t%s\t%s\tbus=%s\n' "$name" "$i" "$rc" "$ms" "$(printf '%s\n' "$out" | grep -ci 'bus error\|BusError')"
    printf '%s\n' "$out" | grep -E '^OK workers|^OK torch_from|Fatal|BusError|^  File ' | head -8 | cut -c1-240 | sed 's/^/    /'
    if [ "$rc" != 0 ] && [ -n "${GVX_DEBUG_LOG:-}${GVX_STRACE:-}" ]; then
      printf '%s\n' "$out" | gzip -1 >"$SAFE_REAL/p11-trace-$(hostname -s)-$$-$name-$i.log.gz"
      echo "    trace kept: $SAFE_REAL/p11-trace-$(hostname -s)-$$-$name-$i.log.gz"
    fi
  done
  printf 'S\t%s\truns=%s\tcrashed=%s\n' "$name" "$REPS" "$crashed"
}

RUN_GVX=$GVX RUN_PY=$PYG RUN_ENVM=("${ENVM[@]}")
run_variant single -- single torch 0
run_variant spawn -- spawn torch "$NPROC"
run_variant spawn_real -e "PYTHONPATH=$REALPP" -- spawn torch "$NPROC"
run_variant spawn_stdlib -- spawn stdlib "$NPROC"

# Control 1: the image's own python3, no host mounts. Its libraries come from
# the image root, not from hostfs.
RUN_PY=python3 RUN_ENVM=(-e HOME=/tmp)
run_variant image_stdlib -- spawn stdlib "$NPROC"

# Control 2: the unmodified upstream binary with plain read-only mounts (no
# symlinks=host, no --user=host). Python is started by its real path.
UP=$EVAL_DIR/bin/rungvx-upstream
if [ -x "$UP" ]; then
  echo "upstream: $("$UP" version </dev/null | head -1)"
  RUN_GVX=$UP RUN_PY=$(realpath -e "$PYG") RUN_ENVM=(-e HOME=/tmp)
  for t in "${TOPS[@]}"; do RUN_ENVM+=(--mount "type=bind,src=$t,dst=$t,readonly"); done
  run_variant upstream_stdlib -- spawn stdlib "$NPROC"
  RUN_PY=python3 RUN_ENVM=(-e HOME=/tmp)
  run_variant upstream_image_stdlib -- spawn stdlib "$NPROC"
else
  echo "note: $UP missing, upstream controls skipped (run eval/build.sh with the upstream tag fetched)"
fi
