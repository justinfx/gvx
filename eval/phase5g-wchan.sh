#!/usr/bin/env bash
# Phase 5g: where the cold scandir waits in the kernel.
#
# Per runtime: create N files in the runtime, then run a cold and a warm
# scandir (lstat each entry). While each scandir runs, a host sampler polls
# /proc/<pid>/task/*/{stat,wchan} of the runtime process and its descendants
# every SAMPLE_US microseconds and counts (state, wchan) pairs. Running (R)
# samples are counted as "R -". Needs no root.
#
# Output rows:
#   S runtime run state wchan samples share
#   X runtime run samples=<total> wall_us_per_op=<guest loop>
#
# Writes only in a fresh directory under the tmp allocation, removed at exit.
#
# Usage:
#   N=2000 RUNTIMES="host gvx-patched" ./phase5g-wchan.sh

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need RUNGVX IMAGE SAFE_TMP NO_WRITE_PREFIX TOOL_MOUNT
N=${N:-2000}
TOP=${TOP:-12}
SAMPLE_US=${SAMPLE_US:-200}
RUNTIMES=${RUNTIMES:-host gvx-patched}

SAFE_REAL=$(realpath -e "$SAFE_TMP") || { echo "FATAL: $SAFE_TMP missing"; exit 1; }
case "$SAFE_REAL" in "$NO_WRITE_PREFIX"/*) echo "FATAL: SAFE_TMP resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
WD="$SAFE_REAL/p5g-$(hostname -s)-$$"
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

# Host sampler. Args: pid sample_us. Prints "count state wchan" lines on exit
# of the sampled process.
SAMPLER='import os, sys, time, collections
root, step = int(sys.argv[1]), int(sys.argv[2]) / 1e6
c = collections.Counter()
def tree(p):
    out, todo = [], [p]
    while todo:
        q = todo.pop(); out.append(q)
        try:
            for t in os.listdir("/proc/%d/task" % q):
                with open("/proc/%d/task/%s/children" % (q, t)) as f:
                    todo += [int(x) for x in f.read().split()]
        except OSError:
            pass
    return out
while os.path.exists("/proc/%d" % root):
    for p in tree(root):
        try:
            tids = os.listdir("/proc/%d/task" % p)
        except OSError:
            continue
        for t in tids:
            b = "/proc/%d/task/%s/" % (p, t)
            try:
                st = open(b + "stat").read().rsplit(")", 1)[1].split()[0]
                w = open(b + "wchan").read().strip() or "-"
            except OSError:
                continue
            if st == "R":
                w = "-"
            c[(st, w)] += 1
    time.sleep(step)
for (st, w), k in c.items():
    print(k, st, w)'

run_cmd() {
  local rt=$1 d="$WD/$1"
  case $rt in
    host) printf '%s\n' python3 ;;
    gvx) printf '%s\n' "$RUNGVX" run -net=none -v "$TOOL_MOUNT:$TOOL_MOUNT:ro" -v "$d:$d" "$IMAGE" python3 ;;
    gvx-patched) printf '%s\n' "$RUNGVX" run -net=none --user=host --umask host \
      --mount "type=bind,src=$TOOL_MOUNT,dst=$TOOL_MOUNT,readonly,symlinks=host,perms=host" \
      --mount "type=bind,src=$d,dst=$d,symlinks=host,perms=host" "$IMAGE" python3 ;;
  esac
}

echo "# phase5g $(git -C "$(dirname "$0")" rev-parse --short HEAD) N=$N SAMPLE_US=$SAMPLE_US"
echo "# S runtime run state wchan samples share  (D = uninterruptible, S = sleeping, R = running)"
for rt in $RUNTIMES; do
  d="$WD/$rt"; mkdir "$d"
  mapfile -t cmd < <(run_cmd "$rt")
  "${cmd[@]}" -c "$LOOP" create "$d" "$N" </dev/null >/dev/null 2>&1
  for run in cold warm; do
    out="$WD/.out.$rt.$run"; smp="$WD/.smp.$rt.$run"
    "${cmd[@]}" -c "$LOOP" scandir "$d" "$N" </dev/null >"$out" 2>&1 &
    pid=$!
    python3 -c "$SAMPLER" "$pid" "$SAMPLE_US" >"$smp"
    wait "$pid"
    wall=$(awk '$1 == "wall_us" { print $2 }' "$out")
    ops=$(awk '$1 == "ops" { print $2 }' "$out")
    tot=$(awk '{ s += $1 } END { print s + 0 }' "$smp")
    awk -v rt="$rt" -v r="$run" -v w="${wall:-0}" -v n="${ops:-0}" -v t="$tot" \
      'BEGIN { printf "X\t%s\t%s\tsamples=%d\twall_us_per_op=%.1f\n", rt, r, t, n ? w / n : 0 }'
    sort -rn "$smp" | head -n "$TOP" | awk -v rt="$rt" -v r="$run" -v t="$tot" \
      '{ printf "S\t%s\t%s\t%s\t%s\t%d\t%.3f\n", rt, r, $2, $3, $1, t ? $1 / t : 0 }'
  done
done
