#!/usr/bin/env bash
# Phase 5f: Go CPU, block and mutex profiles of the cold scandir in gvx-patched.
#
# Creates N files in one sandbox, then profiles a second sandbox that lists
# the directory and lstats each entry (the first, slow listing), and a third
# that does the same again (warm). Prints the top functions of each profile.
# Needs a rungvx built from eval (GVX_PROFILE) and go on PATH for pprof.
# Writes only in a fresh directory under the tmp allocation, removed at exit.
#
# Usage:
#   N=2000 TOP=25 ./phase5f-profile.sh 2>&1 | tee results/phase5f-<tag>.txt

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need RUNGVX IMAGE SAFE_TMP NO_WRITE_PREFIX
N=${N:-2000}
TOP=${TOP:-25}

SAFE_REAL=$(realpath -e "$SAFE_TMP") || { echo "FATAL: $SAFE_TMP missing"; exit 1; }
case "$SAFE_REAL" in "$NO_WRITE_PREFIX"/*) echo "FATAL: SAFE_TMP resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
WD="$SAFE_REAL/p5f-$(hostname -s)-$$"
case "$(realpath -m "$WD")" in "$SAFE_REAL"/*) ;; *) echo "FATAL: unsafe WD"; exit 1 ;; esac
mkdir "$WD" "$WD/d" || exit 1
PROF=$(mktemp -d) || exit 1
trap 'rm -rf -- "$WD" "$PROF"' EXIT

LOOP='import os, sys, time
mode, d, n = sys.argv[1], sys.argv[2], int(sys.argv[3])
t0 = time.monotonic()
if mode == "create":
    for i in range(n):
        os.close(os.open(os.path.join(d, "f%06d" % i), os.O_CREAT | os.O_WRONLY, 0o644))
else:
    for e in os.scandir(d):
        e.stat(follow_symlinks=False)
print("loop_us_per_entry %.1f" % ((time.monotonic() - t0) * 1e6 / n))'

run() { # mode [profile prefix]
  GVX_PROFILE=${2:-} "$RUNGVX" run -net=none -lockdown=false --user=host --umask host \
    --mount "type=bind,src=$WD/d,dst=$WD/d,symlinks=host,perms=host" \
    "$IMAGE" python3 -c "$LOOP" "$1" "$WD/d" "$N" </dev/null
}

echo "WD=$WD N=$N"
run create
for tag in cold warm; do
  echo "=== $tag scandir: $(run scandir "$PROF/$tag")"
  for kind in cpu block mutex; do
    echo "--- $tag $kind ---"
    go tool pprof -top -nodecount="$TOP" "$RUNGVX" "$PROF/$tag.$kind" 2>/dev/null | sed -n '/flat%/,$p'
  done
done
