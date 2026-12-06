#!/usr/bin/env bash
# Phase 5e: guest file operation time against the Sentry's GOMAXPROCS.
#
# Times a python3 loop of N creates, lstats and unlinks inside rungvx
# (patched mounts), and a short fork/exec loop, for each GOMAXPROCS value.
# The loop times itself, so sandbox startup is left out. "default" leaves
# GOMAXPROCS unset (the Go runtime uses every CPU it may run on).
# Writes only in a fresh directory under the tmp allocation, removed at exit.
#
# Usage:
#   ./phase5e-gomaxprocs.sh 2>&1 | tee results/phase5e-<tag>.txt
#   N=2000 REPS=3 PROCS="default 1 2 4 8" ./phase5e-gomaxprocs.sh

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need RUNGVX IMAGE SAFE_TMP NO_WRITE_PREFIX
N=${N:-2000}
REPS=${REPS:-3}
PROCS=${PROCS:-default 1 2 4 8}

SAFE_REAL=$(realpath -e "$SAFE_TMP") || { echo "FATAL: $SAFE_TMP missing"; exit 1; }
case "$SAFE_REAL" in "$NO_WRITE_PREFIX"/*) echo "FATAL: SAFE_TMP resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
WD="$SAFE_REAL/p5e-$(hostname -s)-$$"
case "$(realpath -m "$WD")" in "$SAFE_REAL"/*) ;; *) echo "FATAL: unsafe WD"; exit 1 ;; esac
mkdir "$WD" || exit 1
trap 'rm -rf -- "$WD"' EXIT

# Prints "<op> <ms>" for each phase.
LOOP='import os, sys, time, subprocess
d, n = sys.argv[1], int(sys.argv[2])
ps = [os.path.join(d, "f%06d" % i) for i in range(n)]
def t(op, fn):
    s = time.perf_counter(); fn(); print(op, round((time.perf_counter() - s) * 1000))
fl = os.O_CREAT | os.O_WRONLY
t("create", lambda: [os.close(os.open(p, fl, 0o644)) for p in ps])
t("lstat", lambda: [os.lstat(p) for p in ps])
t("listdir", lambda: os.listdir(d))
t("unlink", lambda: [os.unlink(p) for p in ps])
t("exec200", lambda: [subprocess.run(["/bin/true"]) for _ in range(200)])'

echo "WD=$WD N=$N REPS=$REPS PROCS=$PROCS nproc=$(nproc)"
echo "Columns: R procs rep op ms ; M procs op median_ms"
for p in $PROCS; do
  for r in $(seq "$REPS"); do
    d="$WD/p$p-r$r"; mkdir "$d"
    if [ "$p" = default ]; then envp=(env -u GOMAXPROCS); else envp=(env GOMAXPROCS="$p"); fi
    "${envp[@]}" "$RUNGVX" run -net=none --user=host --umask host \
      --mount "type=bind,src=$d,dst=$d,symlinks=host,perms=host" "$IMAGE" \
      python3 -c "$LOOP" "$d" "$N" </dev/null 2>&1 |
      awk -v p="$p" -v r="$r" 'NF == 2 && $2 ~ /^[0-9]+$/ { printf "R\t%s\t%s\t%s\t%s\n", p, r, $1, $2 }'
  done
done | tee "$WD/rows"
# Median per (procs, op): sort by key then value, take the middle row.
awk -F'\t' '$1 == "R" { print $2 "\t" $4 "\t" $5 }' "$WD/rows" | sort -t$'\t' -k1,1V -k2,2 -k3,3n |
  awk -F'\t' '{ k = $1 "\t" $2; v[k, ++n[k]] = $3; if (!(k in seen)) { seen[k] = 1; order[++m] = k } }
    END { for (i = 1; i <= m; i++) { k = order[i]; print "M\t" k "\t" v[k, int((n[k] + 1) / 2)] } }'
