#!/usr/bin/env bash
# Phase 5h: kernel stacks where the cold gvx scandir blocks.
#
# Creates N files in gvx-patched, then records a cold and a warm gvx-patched
# scandir with perf on the context-switches software event (every switch,
# with call graphs). The kernel stack at a switch is where the thread went
# to sleep. Stacks are folded to the top DEPTH frames and counted.
# Needs perf_event_paranoid <= 1; no root, no tracefs.
#
# Output rows:
#   X run switches=<total> wall_us_per_op=<guest loop>
#   K run count frame;frame;...   (innermost first)
#
# Writes only in a fresh directory under the tmp allocation, removed at exit.
#
# Usage:
#   N=2000 ./phase5h-offcpu.sh

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need RUNGVX IMAGE SAFE_TMP NO_WRITE_PREFIX
N=${N:-2000}
TOP=${TOP:-15}
DEPTH=${DEPTH:-8}
command -v perf >/dev/null || { echo "FATAL: perf not found"; exit 1; }

SAFE_REAL=$(realpath -e "$SAFE_TMP") || { echo "FATAL: $SAFE_TMP missing"; exit 1; }
case "$SAFE_REAL" in "$NO_WRITE_PREFIX"/*) echo "FATAL: SAFE_TMP resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
WD="$SAFE_REAL/p5h-$(hostname -s)-$$"
case "$(realpath -m "$WD")" in "$SAFE_REAL"/*) ;; *) echo "FATAL: unsafe WD"; exit 1 ;; esac
mkdir "$WD" || exit 1
trap 'rm -rf -- "$WD"' EXIT

LOOP='import os, sys, time
mode, d, n = sys.argv[1], sys.argv[2], int(sys.argv[3])
done = 0
t0 = time.monotonic()
if mode == "scandir":
    for e in os.scandir(d):
        e.stat(follow_symlinks=False)
        done += 1
else:
    for i in range(n):
        os.close(os.open(os.path.join(d, "f%06d" % i), os.O_CREAT | os.O_WRONLY, 0o644))
        done += 1
print("ops", done)
print("wall_us", int((time.monotonic() - t0) * 1e6))'

d="$WD/files"; mkdir "$d"
cmd=("$RUNGVX" run -net=none --user=host --umask host
  --mount "type=bind,src=$d,dst=$d,symlinks=host,perms=host" "$IMAGE" python3)

echo "# phase5h $(git -C "$(dirname "$0")" rev-parse --short HEAD) N=$N DEPTH=$DEPTH"
"${cmd[@]}" -c "$LOOP" create "$d" "$N" </dev/null >/dev/null 2>&1
for run in cold warm; do
  data="$WD/perf.$run"; out="$WD/out.$run"
  perf record -q -e context-switches -c 1 -g -o "$data" -- \
    "${cmd[@]}" -c "$LOOP" scandir "$d" "$N" </dev/null >"$out" 2>"$out.err"
  wall=$(awk '$1 == "wall_us" { print $2 }' "$out")
  ops=$(awk '$1 == "ops" { print $2 }' "$out")
  perf script -i "$data" -F comm,tid,ip,sym 2>/dev/null | awk -v depth="$DEPTH" '
    function flush() { if (st != "") c[st]++; st = ""; k = 0 }
    !/^\t/ { flush(); next }
    NF >= 2 { if (k < depth) { st = (k ? st ";" : "") $2; k++ } }
    END { flush(); for (s in c) print c[s], s }' >"$WD/fold.$run"
  tot=$(awk '{ s += $1 } END { print s + 0 }' "$WD/fold.$run")
  awk -v r="$run" -v w="${wall:-0}" -v n="${ops:-0}" -v t="$tot" \
    'BEGIN { printf "X\t%s\tswitches=%d\twall_us_per_op=%.1f\n", r, t, n ? w / n : 0 }'
  [ "$tot" -gt 0 ] || { echo "WARN: no samples; perf stderr:"; head -5 "$out.err"; }
  sort -rn "$WD/fold.$run" | head -n "$TOP" | awk -v r="$run" '{ printf "K\t%s\t%s\t%s\n", r, $1, $2 }'
done
