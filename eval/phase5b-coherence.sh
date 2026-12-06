#!/usr/bin/env bash
# Phase 5b: does the sandbox see host-side changes to NFS files, and how fast?
# Host vs rootless Docker vs gvx.
#
# The guest polls a directory every 200 ms while the host appends to a file,
# creates a file, deletes it, and atomically replaces the first file.
# Writes only in a fresh directory under the tmp allocation, removed at exit.
#
# Usage:
#   ./phase5b-coherence.sh 2>&1 | tee phase5b.txt

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need RUNGVX IMAGE SAFE_TMP NO_WRITE_PREFIX
DUR=${DUR:-34}

SAFE_REAL=$(realpath -e "$SAFE_TMP") || { echo "FATAL: $SAFE_TMP missing"; exit 1; }
case "$SAFE_REAL" in "$NO_WRITE_PREFIX"/*) echo "FATAL: SAFE_TMP resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
WD="$SAFE_REAL/p5b-$(hostname -s)-$$"
case "$(realpath -m "$WD")" in "$SAFE_REAL"/*) ;; *) echo "FATAL: unsafe WD"; exit 1 ;; esac
mkdir "$WD" || exit 1
trap 'rm -rf -- "$WD"' EXIT

now() { date +%s%3N; }

POLL='cd "$D" || exit 1
while [ "$(date +%s%3N)" -lt "$END" ]; do
  echo "P $(date +%s%3N) $(stat -c %s f 2>/dev/null || echo NA) $(ls | wc -l) $(wc -c < f 2>/dev/null || echo NA) $(cat f 2>/dev/null | head -c 6 | tr -c "a-z" _) $(stat -c %a f 2>/dev/null || echo NA) $(stat -c %Y g2 2>/dev/null || echo NA)"
  sleep 0.2
done'

run_case() {
  local rt=$1 d="$WD/$1"
  mkdir "$d"
  printf 'hello\n' >"$d/f"; chmod 644 "$d/f"; : >"$d/g2"; touch -d @1000000000 "$d/g2"
  local start end log
  start=$(now); end=$((start + DUR * 1000)); log=$(mktemp)
  case $rt in
    host)   D="$d" END=$end bash -c "$POLL" >"$log" 2>&1 & ;;
    docker) docker run --rm --pull=never --network none -e D="$d" -e END=$end -v "$d:$d" "$IMAGE" bash -c "$POLL" </dev/null >"$log" 2>&1 & ;;
    gvx)    "$RUNGVX" run -net=none -e D="$d" -e END=$end -v "$d:$d" "$IMAGE" bash -c "$POLL" </dev/null >"$log" 2>&1 & ;;
    gvx-patched) "$RUNGVX" run -net=none --user=host --umask host -e D="$d" -e END=$end --mount "type=bind,src=$d,dst=$d,symlinks=host,perms=host" "$IMAGE" bash -c "$POLL" </dev/null >"$log" 2>&1 & ;;
    gvx-up) "$RUNGVX_UP" run -net=none -e D="$d" -e END=$end -v "$d:$d" "$IMAGE" bash -c "$POLL" </dev/null >"$log" 2>&1 & ;;
    gvx-up-perms) "$RUNGVX_UP" run -net=none --umask host --user="$(id -u):$(id -g)" -e D="$d" -e END=$end --mount "type=bind,src=$d,dst=$d,perms=host" "$IMAGE" bash -c "$POLL" </dev/null >"$log" 2>&1 & ;;
  esac
  local pid=$!
  until grep -q '^P ' "$log" 2>/dev/null; do sleep 0.1; done
  local t0; t0=$(now)
  local ev=()
  sleep 3; ev+=("append $(now)");  printf 'world\n' >>"$d/f"
  sleep 4; ev+=("create $(now)");  : >"$d/g"
  sleep 4; ev+=("delete $(now)");  rm -f "$d/g"
  sleep 4; ev+=("chmod $(now)");   chmod 600 "$d/f"
  sleep 4; ev+=("mtime $(now)");   touch -d @1100000000 "$d/g2"
  sleep 4; ev+=("replace $(now)"); printf 'xyz' >"$d/.f.tmp" && mv -f "$d/.f.tmp" "$d/f"
  wait "$pid"
  printf -- '--- %s ---\n' "$rt"
  grep -v '^P ' "$log" | grep -v '^rungvx: platform' | sed 's/^/  /' | head -5
  local base; base=$(awk '$1=="P"{print $4; exit}' "$log")
  printf '%s\n' "${ev[@]}" | awk -v rt="$rt" -v base="$base" -v lf="$log" '
    BEGIN{ while((getline l < lf)>0){ split(l,a," "); if(a[1]=="P"){n++; ts[n]=a[2]; ss[n]=a[3]; cnt[n]=a[4]; cs[n]=a[5]; head[n]=a[6]; mode[n]=a[7]; mt[n]=a[8]} } }
    { e=$1; t=$2; seen="never"
      for(i=1;i<=n;i++){ if(ts[i]<t) continue
        ok = (e=="append"  && ss[i]==12 && cs[i]==12) ||
             (e=="create"  && cnt[i]==base+1) ||
             (e=="delete"  && cnt[i]==base) ||
             (e=="chmod"   && mode[i]=="600") ||
             (e=="mtime"   && mt[i]=="1100000000") ||
             (e=="replace" && ss[i]==3 && cs[i]==3 && head[i]=="xyz")
        if(ok){ seen=(ts[i]-t)"ms"; break } }
      printf "C\t%s\t%s\t%s\n", rt, e, seen }
    END{ printf "C\t%s\tpolls\t%d\n", rt, n }'
  awk '$1=="P" && $3!=$5 {m++} END{printf "C\t'"$rt"'\tstat_vs_content_mismatch_polls\t%d\n", m+0}' "$log"
  rm -f "$log"
}

echo "WD=$WD DUR=${DUR}s (latency = time from host change to first guest poll that shows it; poll every 200 ms)"
findmnt -T "$WD" -n -o OPTIONS | cut -c1-100
# RUNTIMES picks the runtimes; gvx-up* need bin/rungvx-upstream. chmod is
# expected "never" in the virtual metadata modes (gvx, gvx-up), which keep
# their own modes.
for rt in ${RUNTIMES:-host docker gvx}; do run_case "$rt"; done
