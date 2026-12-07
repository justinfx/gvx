#!/usr/bin/env bash
# Phase 5: NFS performance. Host vs rootless Docker vs gvx (default mode and
# gvx-patched: --user=host --umask host with symlinks=host,perms=host mounts).
# RUNTIMES selects a subset, for example RUNTIMES="host gvx gvx-patched".
# gvx-up and gvx-up-perms run the upstream build (bin/rungvx-upstream, systrap
# only): defaults, and perms=host with --umask host and --user=<uid>:<gid>.
# Append -systrap or -kvm to a gvx runtime to force the backend, for example
# RUNTIMES="host gvx-patched-kvm gvx-patched-systrap".
#
# Writes only in a fresh directory under the tmp allocation, mounted at the
# same realpath in every runtime (gvx cannot follow absolute host symlinks).
# $TOOL_MOUNT is mounted read only. Everything written is removed at the end.
#
# Usage:
#   ./phase5-nfs-perf.sh 2>&1 | tee phase5.txt
#
# Optional env: SIZE_MB (default 2048), NFILES (default 10000), REPS (default 3)

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need RUNGVX IMAGE SAFE_TMP NO_WRITE_PREFIX WALK_ROOT GO_BIN TOOL_MOUNT
SIZE_MB=${SIZE_MB:-2048}
NFILES=${NFILES:-10000}
REPS=${REPS:-3}
GOBIN_NFS=$GO_BIN
PY=/usr/bin/python3

SAFE_REAL=$(realpath -e "$SAFE_TMP") || { echo "FATAL: $SAFE_TMP missing"; exit 1; }
case "$SAFE_REAL" in "$NO_WRITE_PREFIX"/*) echo "FATAL: SAFE_TMP resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
WD="$SAFE_REAL/p5-$(hostname -s)-$$"
case "$(realpath -m "$WD")" in "$SAFE_REAL"/*) ;; *) echo "FATAL: unsafe WD"; exit 1 ;; esac
mkdir "$WD" || exit 1
trap 'rm -rf -- "$WD"' EXIT

sec() { printf '\n=== %s ===\n' "$1"; }

cat >"$WD/bench.py" <<'EOF'
import os, sys, time

def ms(t0):
    return int((time.perf_counter() - t0) * 1000)

def out(tag, name, t, extra=""):
    print(f"B\t{tag}\t{name}\t{t}\t{extra}", flush=True)

tag, mode = sys.argv[1], sys.argv[2]

if mode == "meta":
    d, n = sys.argv[3], int(sys.argv[4])
    os.mkdir(d)
    t0 = time.perf_counter()
    for i in range(n):
        os.close(os.open(f"{d}/f{i}", os.O_CREAT | os.O_WRONLY, 0o644))
    out(tag, "meta_create", ms(t0), f"n={n}")
    t0 = time.perf_counter()
    for i in range(n):
        os.stat(f"{d}/f{i}")
    out(tag, "meta_stat", ms(t0), f"n={n}")
    t0 = time.perf_counter()
    c = sum(1 for e in os.scandir(d) if e.stat(follow_symlinks=False))
    out(tag, "meta_scandir", ms(t0), f"n={c}")
    t0 = time.perf_counter()
    for i in range(n):
        os.unlink(f"{d}/f{i}")
    os.rmdir(d)
    out(tag, "meta_unlink", ms(t0), f"n={n}")

elif mode == "write":
    p, mb = sys.argv[3], int(sys.argv[4])
    buf = os.urandom(1 << 20)
    t0 = time.perf_counter()
    fd = os.open(p, os.O_CREAT | os.O_WRONLY | os.O_TRUNC, 0o644)
    for _ in range(mb):
        os.write(fd, buf)
    os.fsync(fd)
    os.close(fd)
    t = ms(t0)
    out(tag, "seq_write", t, f"{mb / (t / 1000):.0f}MB/s")

elif mode == "read":
    p = sys.argv[3]
    t0 = time.perf_counter()
    fd = os.open(p, os.O_RDONLY)
    n = 0
    while True:
        b = os.read(fd, 1 << 20)
        if not b:
            break
        n += len(b)
    os.close(fd)
    t = ms(t0)
    out(tag, "seq_read", t, f"{n / 1048576 / (t / 1000):.0f}MB/s")

elif mode == "walk":
    root = sys.argv[3]
    t0 = time.perf_counter()
    files = dirs = 0
    for dp, dn, fn in os.walk(root):
        dirs += 1
        for f in fn:
            os.lstat(os.path.join(dp, f))
            files += 1
    out(tag, "walk_lstat", ms(t0), f"dirs={dirs} files={files}")
EOF

drop_cache() {
  "$PY" -c "import os,sys; fd=os.open(sys.argv[1],os.O_RDONLY); os.posix_fadvise(fd,0,0,os.POSIX_FADV_DONTNEED); os.close(fd)" "$1"
}

GOBUILD='set -e; h=$(mktemp -d); cd "$h"; printf "package main\nimport \"fmt\"\nfunc main(){ fmt.Println(1) }\n" > m.go
s=$(date +%s%N); GOCACHE="$h/cache" GOTOOLCHAIN=local GOPROXY=off HOME="$h" '"$GOBIN_NFS"' build -o m m.go
echo "B	$TAG	go_build_cold	$(( ($(date +%s%N)-s)/1000000 ))	"; ./m >/dev/null; rm -rf "$h"'

# A runtime name ending in -systrap or -kvm runs that gvx case with the
# backend forced (e.g. gvx-patched-systrap); the later --backend flag wins
# over the one the rungvx-kvm wrapper adds.
run_in() {
  local rt=$1; shift
  local cmd=$1 be=() tag
  tag=$rt
  case $rt in
    gvx-up*) ;;
    gvx*-systrap) be=(--backend=systrap); rt=${rt%-systrap} ;;
    gvx*-kvm)     be=(--backend=kvm); rt=${rt%-kvm} ;;
  esac
  case $rt in
    host)   TAG=host bash -c "$cmd" </dev/null 2>&1 ;;
    docker) docker run --rm --pull=never --network none -e TAG=docker \
              --mount "type=bind,src=$TOOL_MOUNT,dst=$TOOL_MOUNT,readonly,bind-propagation=rslave" \
              -v "$WD:$WD" "$IMAGE" bash -c "$cmd" </dev/null 2>&1 ;;
    gvx)    "$RUNGVX" run "${be[@]}" -net=none -e TAG="$tag" -v "$TOOL_MOUNT:$TOOL_MOUNT:ro" -v "$WD:$WD" \
              "$IMAGE" bash -c "$cmd" </dev/null 2>&1 | grep -v '^rungvx: platform' ;;
    gvx-up) "$RUNGVX_UP" run -net=none -e TAG="$tag" -v "$TOOL_MOUNT:$TOOL_MOUNT:ro" -v "$WD:$WD" \
              "$IMAGE" bash -c "$cmd" </dev/null 2>&1 | grep -v '^rungvx: platform' ;;
    gvx-up-perms)
            "$RUNGVX_UP" run -net=none --umask host --user="$(id -u):$(id -g)" -e TAG="$tag" \
              --mount "type=bind,src=$TOOL_MOUNT,dst=$TOOL_MOUNT,readonly,perms=host" \
              --mount "type=bind,src=$WD,dst=$WD,perms=host" \
              "$IMAGE" bash -c "$cmd" </dev/null 2>&1 | grep -v '^rungvx: platform' ;;
    gvx-patched)
            "$RUNGVX" run "${be[@]}" -net=none --user=host --umask host -e TAG="$tag" \
              --mount "type=bind,src=$TOOL_MOUNT,dst=$TOOL_MOUNT,readonly,symlinks=host,perms=host" \
              --mount "type=bind,src=$WD,dst=$WD,symlinks=host,perms=host" \
              "$IMAGE" bash -c "$cmd" </dev/null 2>&1 | grep -v '^rungvx: platform' ;;
  esac
}

RUNTIMES=${RUNTIMES:-host docker gvx gvx-patched}

sec "info"
echo "RUNTIMES=$RUNTIMES WD=$WD SIZE_MB=$SIZE_MB NFILES=$NFILES REPS=$REPS WALK_ROOT=$WALK_ROOT"
findmnt -T "$WD" -n -o SOURCE,OPTIONS | cut -c1-120
uptime

sec "prime walk root (host, so all runtimes start attribute-cache warm)"
TAG=prime "$PY" "$WD/bench.py" prime walk "$WALK_ROOT"

LOG=$(mktemp)
for rt in $RUNTIMES; do
  sec "$rt"
  for ((r = 1; r <= REPS; r++)); do
    run_in "$rt" "$PY $WD/bench.py \$TAG meta $WD/m-$rt-$r $NFILES"
  done
  run_in "$rt" "$PY $WD/bench.py \$TAG write $WD/big-$rt $SIZE_MB"
  drop_cache "$WD/big-$rt"
  run_in "$rt" "$PY $WD/bench.py \$TAG read $WD/big-$rt"
  run_in "$rt" "$PY $WD/bench.py \$TAG read $WD/big-$rt" | sed 's/seq_read/seq_read_cached/'
  rm -f -- "$WD/big-$rt"
  for ((r = 1; r <= REPS; r++)); do
    run_in "$rt" "$PY $WD/bench.py \$TAG walk $WALK_ROOT"
  done
  for ((r = 1; r <= REPS; r++)); do
    run_in "$rt" "$GOBUILD"
  done
  ls -A "$WD" | grep -v '^bench.py$' | sed 's/^/  leftover: /'
done 2>&1 | tee "$LOG"

sec "summary (median ms over reps; throughput in extra)"
awk -F'\t' '$1=="B"{k=$3; v[$2,k]=v[$2,k]" "$4; x[$2,k]=$5; if(!(k in s)){s[k]=1; o[++n]=k}}
  function med(str,  a,m,i,j,t){m=split(str,a," "); for(i=1;i<=m;i++)for(j=i+1;j<=m;j++)if(a[j]+0<a[i]+0){t=a[i];a[i]=a[j];a[j]=t} return m?a[int((m+1)/2)]:"-"}
  END{ nt=split(rts,T," "); printf "%-17s","test"; for(i=1;i<=nt;i++) printf "%-22s",T[i]; print "";
       for(j=1;j<=n;j++){ printf "%-17s",o[j]; for(i=1;i<=nt;i++){ m=med(v[T[i],o[j]]); e=x[T[i],o[j]]; if(e ~ /MB\/s/) m=m" ("e")"; printf "%-22s",m } print "" } }' rts="$RUNTIMES" "$LOG"
rm -f "$LOG"
