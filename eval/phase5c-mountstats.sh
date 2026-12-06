#!/usr/bin/env bash
# Phase 5c: NFS RPCs per file operation, host vs gvx.
# See eval/specs/hostfs-create-lookup.md section 9.1.
#
# For each runtime and mode, snapshots the per-op counters of the NFS mount
# that holds the test directory (/proc/self/mountstats), runs a loop over N
# files, snapshots again and prints the delta per file. A run with N=0 in the
# same runtime is subtracted, so sandbox startup and mount setup do not count.
# Other activity on the same NFS mount adds noise; run on a quiet host and
# compare REPS runs.
#
# Modes:
#   create       open(O_CREAT|O_WRONLY), close
#   create_excl  open(O_CREAT|O_EXCL|O_WRONLY), close
#   scandir      list the files left by create and lstat each entry
#   unlink       unlink the files left by create
#   create_stat  create as above, then stat each file in the same process
#                (as phase5 meta); subtract create to get the stat RPCs
#
# Writes only in a fresh directory under the tmp allocation, removed at exit.
#
# Usage:
#   ./phase5c-mountstats.sh 2>&1 | tee results/phase5c-<tag>.txt
#   N=1000 REPS=3 RUNTIMES="host gvx gvx-patched" ./phase5c-mountstats.sh

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need RUNGVX IMAGE SAFE_TMP NO_WRITE_PREFIX
N=${N:-1000}
REPS=${REPS:-3}
RUNTIMES=${RUNTIMES:-host gvx}

SAFE_REAL=$(realpath -e "$SAFE_TMP") || { echo "FATAL: $SAFE_TMP missing"; exit 1; }
case "$SAFE_REAL" in "$NO_WRITE_PREFIX"/*) echo "FATAL: SAFE_TMP resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
WD="$SAFE_REAL/p5c-$(hostname -s)-$$"
case "$(realpath -m "$WD")" in "$SAFE_REAL"/*) ;; *) echo "FATAL: unsafe WD"; exit 1 ;; esac
mkdir "$WD" || exit 1
trap 'rm -rf -- "$WD"' EXIT

MNT=$(findmnt -T "$WD" -n -o TARGET)
FST=$(findmnt -T "$WD" -n -o FSTYPE)
case "$FST" in nfs|nfs4) ;; *) echo "FATAL: $WD is on $FST, not NFS"; exit 1 ;; esac
grep -q " mounted on $MNT with fstype nfs" /proc/self/mountstats || { echo "FATAL: $MNT not in /proc/self/mountstats"; exit 1; }

# Per-op counts ("OP count" lines) and execute time ("OP.ms ms" lines) for
# the mount at $MNT. Execute time is field 9 of a per-op row: from queueing
# the RPC to its reply, summed over calls.
snap() {
  awk -v m="$MNT" '
    /^device / { cur = ($5 == m) ; next }
    cur && /per-op statistics/ { ops = 1; next }
    cur && ops && $1 ~ /^[A-Z_0-9]+:$/ { sub(":", "", $1); print $1, $2; print $1 ".ms", $9 }
  ' /proc/self/mountstats
}

# The loop, run with python3 in every runtime. Args: mode dir n
LOOP='import os, sys
mode, d, n = sys.argv[1], sys.argv[2], int(sys.argv[3])
if mode == "scandir":
    if n:
        for e in os.scandir(d):
            e.stat(follow_symlinks=False)
    sys.exit(0)
fl = {"create": os.O_CREAT | os.O_WRONLY, "create_excl": os.O_CREAT | os.O_EXCL | os.O_WRONLY, "create_stat": os.O_CREAT | os.O_WRONLY}
for i in range(n):
    p = os.path.join(d, "f%06d" % i)
    if mode == "unlink":
        os.unlink(p)
    else:
        os.close(os.open(p, fl[mode], 0o644))
if mode == "create_stat":
    for i in range(n):
        os.stat(os.path.join(d, "f%06d" % i))'

run_loop() { # runtime mode dir n
  local rt=$1 mode=$2 d=$3 n=$4
  case $rt in
    host) python3 -c "$LOOP" "$mode" "$d" "$n" ;;
    gvx)  "$RUNGVX" run -net=none -v "$d:$d" "$IMAGE" python3 -c "$LOOP" "$mode" "$d" "$n" </dev/null 2>&1 | { grep -v '^rungvx: platform' || true; }; return "${PIPESTATUS[0]}" ;;
    gvx-up) "$RUNGVX_UP" run -net=none -v "$d:$d" "$IMAGE" python3 -c "$LOOP" "$mode" "$d" "$n" </dev/null 2>&1 | { grep -v '^rungvx: platform' || true; }; return "${PIPESTATUS[0]}" ;;
    gvx-up-perms) "$RUNGVX_UP" run -net=none --umask host --user="$(id -u):$(id -g)" --mount "type=bind,src=$d,dst=$d,perms=host" "$IMAGE" python3 -c "$LOOP" "$mode" "$d" "$n" </dev/null 2>&1 | { grep -v '^rungvx: platform' || true; }; return "${PIPESTATUS[0]}" ;;
    gvx-patched) "$RUNGVX" run -net=none --user=host --umask host --mount "type=bind,src=$d,dst=$d,symlinks=host,perms=host" "$IMAGE" python3 -c "$LOOP" "$mode" "$d" "$n" </dev/null 2>&1 | { grep -v '^rungvx: platform' || true; }; return "${PIPESTATUS[0]}" ;;
    docker) docker run --rm --pull=never --network none -v "$d:$d" "$IMAGE" python3 -c "$LOOP" "$mode" "$d" "$n" </dev/null ;;
  esac
}

measure() { # runtime mode dir n -> "OP delta" lines
  local a b
  a=$(snap)
  run_loop "$@" || echo "WARN: loop failed: $*" >&2
  b=$(snap)
  join <(sort <<<"$a") <(sort <<<"$b") | awk 'NF == 3 { d = $3 - $2; if (d) print $1, d }'
}

echo "WD=$WD MNT=$MNT N=$N REPS=$REPS RUNTIMES=$RUNTIMES"
findmnt -T "$WD" -n -o OPTIONS | cut -c1-160
echo "Columns: runtime mode rep op per_file total (delta minus N=0 baseline; total undivided; OP.ms rows are RPC execute ms)"

for rt in $RUNTIMES; do
  for rep in $(seq "$REPS"); do
    for mode in ${MODES:-create create_excl create_stat}; do
      d="$WD/$rt-$mode-$rep"; mkdir "$d"
      base=$(measure "$rt" "$mode" "$d" 0)
      main=$(measure "$rt" "$mode" "$d" "$N")
      [ "$(find "$d" -maxdepth 1 -name 'f*' | wc -l)" -eq "$N" ] || echo "WARN: $rt $mode: file count != $N"
      join -a1 -a2 -e0 -o 0,1.2,2.2 <(sort <<<"$main") <(sort <<<"$base") | awk 'NF == 3' |
        awk -v rt="$rt" -v m="$mode" -v r="$rep" -v n="$N" '{ printf "R\t%s\t%s\t%s\t%s\t%.3f\t%d\n", rt, m, r, $1, ($2 - $3) / n, $2 - $3 }'
      if [ "$mode" = create ]; then
        base=$(measure "$rt" scandir "$d" 0)
        main=$(measure "$rt" scandir "$d" "$N")
        join -a1 -a2 -e0 -o 0,1.2,2.2 <(sort <<<"$main") <(sort <<<"$base") | awk 'NF == 3' |
          awk -v rt="$rt" -v r="$rep" -v n="$N" '{ printf "R\t%s\tscandir\t%s\t%s\t%.3f\t%d\n", rt, r, $1, ($2 - $3) / n, $2 - $3 }'
        base=$(measure "$rt" unlink "$d" 0)
        main=$(measure "$rt" unlink "$d" "$N")
        join -a1 -a2 -e0 -o 0,1.2,2.2 <(sort <<<"$main") <(sort <<<"$base") | awk 'NF == 3' |
          awk -v rt="$rt" -v r="$rep" -v n="$N" '{ printf "R\t%s\tunlink\t%s\t%s\t%.3f\t%d\n", rt, r, $1, ($2 - $3) / n, $2 - $3 }'
      fi
    done
  done
done
