#!/usr/bin/env bash
# Phase 14: validate the wins in eval/perf-review.md. Sections (SECTIONS,
# default all):
#   sysfs          host settings that decide win 2 (huge pages for guest memory)
#   mmap           win 1: mmap and touch a file on a bind mount (hostfs, which
#                  copies 64 KiB chunks) vs the same file in guest tmpfs (direct
#                  memory-file mapping, a proxy for the fix) vs the host
#   memlimit       win 1: do the chunk copies count against --memory? An anon
#                  allocation of the same size is the control
#   mapcount       win 1 risk: touch a large sparse mapped file; peak host
#                  mappings of the sandbox process tree vs vm.max_map_count
#   torch          win 1 on the real job: import torch from the host env twice in
#                  one sandbox (cold, then warm chunks) and on the host; the
#                  touched .so size gives an estimate of the chunk-fill share
#   sentrypreempt  experiment 1: GODEBUG=asyncpreemptoff=1 on rungvx itself
#                  (the Sentry), not the guest: startup, program starts, CPU loop
#   gopreempt      experiment 2: GODEBUG=asyncpreemptoff=1 in the guest on a
#                  cold go build (needs GO_BIN and TOOL_MOUNT, as phase5)
#   hugepages      win 2 A/B: GVX_HUGEPAGES=off vs on (needs a gvx with the
#                  gvx-hugepages patch and shmem_enabled advise or better):
#                  anon faults, program starts, cold go build; peak host
#                  ShmemHugePages proves huge pages were used
# Every gvx case runs on systrap, and on KVM when /dev/kvm is usable. The end
# prints medians of every metric and one verdict per win.
#
# Writes only in fresh directories under SAFE_TMP and P14_LOCAL_DIR (both
# checked against NO_WRITE_PREFIX), mounted read only into the sandbox, and
# removed on exit.
#
# Usage:
#   ./phase14-perf-wins.sh 2>&1 | tee phase14.txt
#
# Optional env: REPS (3), SECTIONS, P14_LOCAL_DIR (local disk, e.g. /tmp/$USER;
# adds a local-disk mmap case and holds the sparse file), P14_SIZE_MB (1024),
# P14_BIG_GB (6), P14_MEM_LIMIT (768m), P14_STARTS (10), P14_SPAWNS (500),
# HOST_PYTHON (python3, needs torch for the torch section), MOUNT_ROOTS.

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need RUNGVX IMAGE SAFE_TMP NO_WRITE_PREFIX
REPS=${REPS:-3}
SECTIONS=${SECTIONS:-"sysfs mmap memlimit mapcount torch sentrypreempt gopreempt hugepages"}
SIZE_MB=${P14_SIZE_MB:-1024}
BIG_GB=${P14_BIG_GB:-6}
MEM_LIMIT=${P14_MEM_LIMIT:-768m}
STARTS=${P14_STARTS:-10}
SPAWNS=${P14_SPAWNS:-500}
HOST_PYTHON=${HOST_PYTHON:-python3}
command -v go >/dev/null || { [ -n "${GO_BIN:-}" ] && export PATH="$(dirname "$GO_BIN"):$PATH"; }
command -v go >/dev/null || { echo "FATAL: go not found; put it on PATH or set GO_BIN"; exit 1; }

has() { case " $SECTIONS " in *" $1 "*) return 0 ;; esac; return 1; }
sec() { printf '\n=== %s ===\n' "$1"; }

safe_dir() { # safe_dir <base> <name>: a fresh directory under base, never inside NO_WRITE_PREFIX
  local base d
  base=$(realpath -e "$1") || { echo "FATAL: $1 missing" >&2; return 1; }
  case "$base/" in "$NO_WRITE_PREFIX"/*) echo "FATAL: $1 resolves inside $NO_WRITE_PREFIX" >&2; return 1 ;; esac
  d="$base/$2-$(hostname -s)-$$"
  case "$(realpath -m "$d")" in "$base"/*) ;; *) echo "FATAL: unsafe dir $d" >&2; return 1 ;; esac
  mkdir "$d" && echo "$d"
}

WD=$(safe_dir "$SAFE_TMP" p14) || exit 1
LWD=
if [ -n "${P14_LOCAL_DIR:-}" ]; then
  LWD=$(safe_dir "$P14_LOCAL_DIR" p14) || { rm -rf -- "$WD"; exit 1; }
fi
MAIN_PID=$BASHPID
trap '[ "$BASHPID" = "$MAIN_PID" ] && rm -rf -- "$WD" ${LWD:+"$LWD"}' EXIT
RES=$WD/results.tsv
: >"$RES"

CASES=systrap
if [ -r /dev/kvm ] && [ -w /dev/kvm ]; then CASES="systrap kvm"; fi

# ---------------------------------------------------------------- bench
cat >"$WD/p14bench.go" <<'EOF'
package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime/debug"
	"strconv"
	"syscall"
	"time"
)

var sink byte

func out(c, l, m string, v float64, extra string) {
	fmt.Printf("R\t%s\t%s\t%s\t%.3f\t%s\n", c, l, m, v, extra)
}

func since(t time.Time) float64 { return float64(time.Since(t).Nanoseconds()) / 1e6 }

const page = 4096

// touch reads one byte per step bytes, in address order (seq) or in a fixed
// permutation (rand). 7919 is prime, so i*7919 mod n visits every index once
// for the power-of-two sizes used here.
func touch(b []byte, order string, step int) {
	n := len(b) / step
	if order == "rand" {
		for i := 0; i < n; i++ {
			sink += b[(i*7919%n)*step]
		}
		return
	}
	for i := 0; i < n; i++ {
		sink += b[i*step]
	}
}

func mapFile(p string) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	return syscall.Mmap(int(f.Fd()), 0, int(st.Size()), syscall.PROT_READ, syscall.MAP_PRIVATE)
}

func main() {
	mode, c, l := os.Args[1], os.Args[2], os.Args[3]
	// A SIGBUS or SIGSEGV on a mapped page becomes a panic that we report.
	debug.SetPanicOnFault(true)
	defer func() {
		if r := recover(); r != nil {
			out(c, l, "error", 1, fmt.Sprint(r))
			os.Exit(2)
		}
	}()
	fail := func(err error) {
		out(c, l, "error", 1, err.Error())
		os.Exit(1)
	}
	switch mode {
	case "mmap": // mmap <case> <label> <file> <seq|rand>
		file, order := os.Args[4], os.Args[5]
		b, err := mapFile(file)
		if err != nil {
			fail(err)
		}
		mb := len(b) >> 20
		t := time.Now()
		touch(b, order, page)
		ms := since(t)
		out(c, l, "first_ms", ms, fmt.Sprintf("size_mb=%d MB/s=%.0f", mb, float64(mb)/ms*1000))
		t = time.Now()
		touch(b, order, page)
		out(c, l, "second_ms", since(t), "same mapping, no faults")
		syscall.Munmap(b)
		if b, err = mapFile(file); err != nil {
			fail(err)
		}
		t = time.Now()
		touch(b, order, page)
		out(c, l, "remap_ms", since(t), "new mapping, data already cached")
		syscall.Munmap(b)
		f, err := os.Open(file)
		if err != nil {
			fail(err)
		}
		buf := make([]byte, 1<<20)
		t = time.Now()
		for off := int64(0); ; {
			n, err := f.ReadAt(buf, off)
			off += int64(n)
			if err != nil || n == 0 {
				break
			}
		}
		out(c, l, "read_ms", since(t), "pread 1 MiB blocks")
	case "alloc": // alloc <case> <label> <mb>
		mb, _ := strconv.Atoi(os.Args[4])
		t := time.Now()
		b := make([]byte, mb<<20)
		for i := 0; i < len(b); i += page {
			b[i] = 1
		}
		out(c, l, "alloc_ms", since(t), fmt.Sprintf("size_mb=%d", mb))
	case "mapcount": // mapcount <case> <label> <file> <hold seconds>
		hold, _ := strconv.Atoi(os.Args[5])
		b, err := mapFile(os.Args[4])
		if err != nil {
			fail(err)
		}
		t := time.Now()
		const gib = 1 << 30
		for g := 0; g*gib < len(b); g++ {
			end := min((g+1)*gib, len(b))
			touch(b[g*gib:end], "seq", 64<<10)
			out(c, l, "touched_gb", float64(g+1), "")
		}
		out(c, l, "mapcount_ms", since(t), fmt.Sprintf("size_gb=%d one byte per 64 KiB", len(b)>>30))
		time.Sleep(time.Duration(hold) * time.Second)
	case "spawn": // spawn <case> <label> <n>
		n, _ := strconv.Atoi(os.Args[4])
		t := time.Now()
		for i := 0; i < n; i++ {
			if err := exec.Command("/bin/true").Run(); err != nil {
				fail(err)
			}
		}
		out(c, l, "spawn_us", since(t)*1000/float64(n), fmt.Sprintf("n=%d", n))
	case "reg": // reg <case> <label>
		t := time.Now()
		x := uint64(88172645463325252)
		for i := 0; i < 1_000_000_000; i++ {
			x ^= x << 13
			x ^= x >> 7
			x ^= x << 17
		}
		sink += byte(x)
		out(c, l, "reg_ms", since(t), "n=1e9")
	default:
		fail(fmt.Errorf("unknown mode %q", mode))
	}
}
EOF
( cd "$WD" && CGO_ENABLED=0 GOFLAGS= go build -o p14bench p14bench.go ) || { echo "FATAL: go build of the bench failed"; exit 1; }
B=$WD/p14bench

# ---------------------------------------------------------------- helpers
# gv <case> <args...>: one gvx run with the backend forced (a later --backend
# wins over the one the rungvx-kvm wrapper adds). SENV prefixes the rungvx
# command itself, for the Sentry's own environment.
SENV=(env -u GODEBUG)
gv() { local c=$1; shift; "${SENV[@]}" "$RUNGVX" run --backend="$c" -net=none "$@"; }

# Mounts of the work directories, read only at the same paths.
MNT=(-v "$WD:$WD:ro")
[ -n "$LWD" ] && MNT+=(-v "$LWD:$LWD:ro")

# sample_tree <pid> <file>: until pid exits, every 0.2 s, sum over pid and its
# descendants the lines of /proc/*/maps and RssShmem, RssFile, RssAnon. Writes
# the peaks: maps, shmem MiB, file MiB, anon MiB, processes whose maps were
# unreadable (at the peak sample).
sample_tree() {
  local root=$1 f=$2 mm=0 ms=0 mf=0 ma=0 mu=0
  local pids p m s fl a u x st
  while kill -0 "$root" 2>/dev/null; do
    pids=$(ps -e -o pid=,ppid= | awk -v r="$root" '{pp[$1]=$2} END{in_[r]=1; ch=1; while(ch){ch=0; for(p in pp) if(!(p in in_) && (pp[p] in in_)){in_[p]=1; ch=1}} for(p in in_) print p}')
    m=0; s=0; fl=0; a=0; u=0
    for p in $pids; do
      if x=$(wc -l 2>/dev/null </proc/"$p"/maps); then m=$((m + x)); else u=$((u + 1)); fi
      st=$(awk '/^RssShmem/{s=$2} /^RssFile/{f=$2} /^RssAnon/{a=$2} END{print s+0, f+0, a+0}' /proc/"$p"/status 2>/dev/null) || continue
      set -- $st
      s=$((s + ${1:-0})); fl=$((fl + ${2:-0})); a=$((a + ${3:-0}))
    done
    [ "$m" -gt "$mm" ] && { mm=$m; mu=$u; }
    [ "$s" -gt "$ms" ] && ms=$s
    [ "$fl" -gt "$mf" ] && mf=$fl
    [ "$a" -gt "$ma" ] && ma=$a
    sleep 0.2
  done
  echo "$mm $((ms / 1024)) $((mf / 1024)) $((ma / 1024)) $mu" >"$f"
}

# rec <section> <case> <label> <cmd...>: run cmd, keep its R lines under the
# section, show up to 15 other lines, record rc and wall time. With SAMPLE=1,
# also record the peaks of sample_tree.
SAMPLE=0
rec() {
  local s=$1 c=$2 l=$3; shift 3
  local o=$WD/out.$BASHPID t0 rc w pid
  t0=$(date +%s%N)
  if [ "$SAMPLE" = 1 ]; then
    "$@" </dev/null >"$o" 2>&1 &
    pid=$!
    sample_tree "$pid" "$o.samp" &
    local sp=$!
    wait "$pid"; rc=$?
    wait "$sp"
  else
    "$@" </dev/null >"$o" 2>&1; rc=$?
  fi
  w=$(( ($(date +%s%N) - t0) / 1000000 ))
  grep $'^R\t' "$o" | sed "s/^R\t/R\t$s\t/" | tee -a "$RES"
  grep -v $'^R\t' "$o" | grep -v '^rungvx: platform' | head -n 15 | sed 's/^/  | /'
  printf 'R\t%s\t%s\t%s\trc\t%d\t\nR\t%s\t%s\t%s\twall_ms\t%d\t\n' "$s" "$c" "$l" "$rc" "$s" "$c" "$l" "$w" | tee -a "$RES"
  if [ "$SAMPLE" = 1 ] && [ -s "$o.samp" ]; then
    read -r mm ms mf ma mu <"$o.samp"
    printf 'R\t%s\t%s\t%s\t%s\t%s\t\n' "$s" "$c" "$l" maps_max "$mm" "$s" "$c" "$l" shmem_max_mb "$ms" \
      "$s" "$c" "$l" file_max_mb "$mf" "$s" "$c" "$l" anon_max_mb "$ma" "$s" "$c" "$l" maps_unreadable "$mu" | tee -a "$RES"
  fi
  rm -f "$o" "$o.samp"
}

prime() { cat "$1" >/dev/null; }

# ---------------------------------------------------------------- info
sec "info"
echo "image=$IMAGE cases=$CASES reps=$REPS size_mb=$SIZE_MB big_gb=$BIG_GB mem_limit=$MEM_LIMIT"
echo "share=$WD ($(findmnt -n -o FSTYPE -T "$WD"))"
[ -n "$LWD" ] && echo "local=$LWD ($(findmnt -n -o FSTYPE -T "$LWD"))"
echo "host: $(uname -r), $(nproc) cpus, $(awk '/MemTotal/{printf "%.0f GiB", $2/1048576}' /proc/meminfo); $(uptime)"

if has sysfs; then
  sec "sysfs (win 2 needs shmem_enabled advise, within_size, always or force)"
  for k in enabled shmem_enabled defrag; do
    v=$(sed 's/.*\[\(.*\)\].*/\1/' "/sys/kernel/mm/transparent_hugepage/$k" 2>/dev/null || echo unknown)
    printf 'R\tsysfs\thost\tthp\t%s\t%s\t\n' "$k" "$v" | tee -a "$RES"
  done
  printf 'R\tsysfs\thost\tvm\tmax_map_count\t%s\t\n' "$(cat /proc/sys/vm/max_map_count)" | tee -a "$RES"
fi

# ---------------------------------------------------------------- files
LOCS="share"
DATA_share=$WD/data.bin
if has mmap || has memlimit; then
  head -c "$((SIZE_MB << 20))" /dev/urandom >"$DATA_share" || exit 1
  if [ -n "$LWD" ]; then
    LOCS="share local"
    DATA_local=$LWD/data.bin
    cp "$DATA_share" "$DATA_local" || exit 1
  fi
fi

# ---------------------------------------------------------------- mmap
if has mmap; then
  sec "mmap: first touch of a ${SIZE_MB} MiB mapped file (host page cache warm)"
  for ((r = 1; r <= REPS; r++)); do
    for loc in $LOCS; do
      v=DATA_$loc; f=${!v}
      for order in seq rand; do
        prime "$f"
        rec mmap host "$loc-$order" "$B" mmap host "$loc-$order" "$f" "$order"
        for c in $CASES; do
          prime "$f"
          rec mmap "$c" "hostfs-$loc-$order" gv "$c" "${MNT[@]}" "$IMAGE" "$B" mmap "$c" "hostfs-$loc-$order" "$f" "$order"
          if [ "$loc" = share ]; then
            rec mmap "$c" "tmpfs-$order" gv "$c" "${MNT[@]}" "$IMAGE" sh -c \
              'cp "$1" /tmp/p14.bin && exec "$2" mmap "$3" "$4" /tmp/p14.bin "$5"' sh "$f" "$B" "$c" "tmpfs-$order" "$order"
          fi
        done
      done
    done
  done
fi

# ---------------------------------------------------------------- memlimit
if has memlimit; then
  sec "memlimit: ${SIZE_MB} MiB mapped file vs ${SIZE_MB} MiB anon under --memory $MEM_LIMIT"
  f=$DATA_share
  for c in $CASES; do
    prime "$f"
    rec memlimit "$c" mapped gv "$c" --memory "$MEM_LIMIT" "${MNT[@]}" "$IMAGE" "$B" mmap "$c" mapped "$f" seq
    rec memlimit "$c" anon gv "$c" --memory "$MEM_LIMIT" "${MNT[@]}" "$IMAGE" "$B" alloc "$c" anon "$SIZE_MB"
  done
  if command -v systemd-run >/dev/null && systemd-run --user --scope -q -p MemoryMax="$MEM_LIMIT" true 2>/dev/null; then
    prime "$f"
    rec memlimit host mapped systemd-run --user --scope -q -p MemoryMax="$MEM_LIMIT" -p MemorySwapMax=0 "$B" mmap host mapped "$f" seq
    rec memlimit host anon systemd-run --user --scope -q -p MemoryMax="$MEM_LIMIT" -p MemorySwapMax=0 "$B" alloc host anon "$SIZE_MB"
  else
    echo "  host rows skipped: no user systemd scope with MemoryMax"
  fi
fi

# ---------------------------------------------------------------- mapcount
if has mapcount && [ "$BIG_GB" -gt 0 ]; then
  BD=${LWD:-$WD}
  BIG=$BD/big.bin
  sec "mapcount: ${BIG_GB} GiB sparse file in $BD, one byte per 64 KiB (vm.max_map_count $(cat /proc/sys/vm/max_map_count))"
  [ -z "$LWD" ] && echo "  note: no P14_LOCAL_DIR; the sparse file is on $(findmnt -n -o FSTYPE -T "$WD"), which may read the holes over the network"
  truncate -s "${BIG_GB}G" "$BIG" || exit 1
  prime "$BIG"
  SAMPLE=1
  rec mapcount host big "$B" mapcount host big "$BIG" 3
  for c in $CASES; do
    rec mapcount "$c" big gv "$c" "${MNT[@]}" "$IMAGE" "$B" mapcount "$c" big "$BIG" 3
  done
  SAMPLE=0
  rm -f "$BIG"
fi

# ---------------------------------------------------------------- torch
if has torch; then
  sec "torch: import torch twice per sandbox (cold, then warm chunks) and twice on the host"
  if PYH=$(command -v "$HOST_PYTHON") && "$PYH" -c 'import torch' >/dev/null 2>&1; then
    cat >"$WD/imp.py" <<'EOF'
import sys, time
c, l = sys.argv[1], sys.argv[2]
t = time.perf_counter()
import torch
ms = (time.perf_counter() - t) * 1000
size = rss = 0
files = set()
cur = None
for line in open("/proc/self/smaps"):
    p = line.split()
    if len(p) >= 5 and "-" in p[0] and not p[0].endswith(":"):
        cur = p[5] if len(p) >= 6 and ".so" in p[5] else None
        if cur:
            files.add(cur)
    elif cur and p[0] == "Size:":
        size += int(p[1])
    elif cur and p[0] == "Rss:":
        rss += int(p[1])
print(f"R\t{c}\t{l}\timport_ms\t{ms:.1f}\ttorch {torch.__version__}")
print(f"R\t{c}\t{l}\tso_size_mb\t{size / 1024:.1f}\t")
print(f"R\t{c}\t{l}\tso_rss_mb\t{rss / 1024:.1f}\t")
print(f"R\t{c}\t{l}\tso_files\t{len(files)}\t")
EOF
    read -r PREFIX TORCHDIR < <("$PYH" -c 'import sys,os,torch; print(os.path.realpath(sys.prefix), os.path.realpath(os.path.dirname(os.path.dirname(torch.__file__))))')
    echo "python=$PYH prefix=$PREFIX torch=$TORCHDIR"
    read -r -a TOPS <<<"${MOUNT_ROOTS:-}"
    under() { local t; for t in "${TOPS[@]}"; do case "$1/" in "$t"/*) return 0 ;; esac; done; return 1; }
    for d in "$PREFIX" "$TORCHDIR" "$(dirname "$PYH")"; do under "$d" || TOPS+=("$d"); done
    ENVM=(--user=host)
    for t in "${TOPS[@]}"; do ENVM+=(--mount "type=bind,src=$t,dst=$t,readonly,symlinks=host"); done
    for v in PATH LD_LIBRARY_PATH PYTHONPATH PYTHONHOME VIRTUAL_ENV CONDA_PREFIX; do
      [ -n "${!v:-}" ] && ENVM+=(-e "$v=${!v}")
    done
    ENVM+=(-e HOME=/tmp -e "USER=${USER:-$(id -un)}" -e "LOGNAME=${LOGNAME:-$(id -un)}")
    echo "mounts: ${TOPS[*]}"
    "$PYH" "$WD/imp.py" prime prime >/dev/null 2>&1
    # The source goes in with -c, so the guest never opens a file from the
    # work dir (under a host mount without perms=host it is unreadable).
    IMP=$(cat "$WD/imp.py")
    TWICE='"$1" -c "$2" "$3" import1; "$1" -c "$2" "$3" import2'
    for ((r = 1; r <= REPS; r++)); do
      rec torch host imports bash -c "$TWICE" sh "$PYH" "$IMP" host
      for c in $CASES; do
        rec torch "$c" imports gv "$c" "${ENVM[@]}" "$IMAGE" sh -c "$TWICE" sh "$PYH" "$IMP" "$c"
      done
    done
  else
    echo "  skipped: $HOST_PYTHON cannot import torch"
  fi
fi

# ---------------------------------------------------------------- sentrypreempt
if has sentrypreempt; then
  sec "sentrypreempt: GODEBUG=asyncpreemptoff=1 on rungvx (the Sentry), not the guest"
  for ((r = 1; r <= REPS; r++)); do
    for c in $CASES; do
      for v in default nopreempt; do
        if [ "$v" = nopreempt ]; then SENV=(env GODEBUG=asyncpreemptoff=1); else SENV=(env -u GODEBUG); fi
        for ((i = 1; i <= STARTS; i++)); do
          rec sentrypreempt "$c" "$v-start" gv "$c" "$IMAGE" /bin/true
        done 2>&1 | grep -v $'\trc\t0\t' | grep -v $'\twall_ms\t'
        rec sentrypreempt "$c" "$v" gv "$c" "${MNT[@]}" "$IMAGE" "$B" spawn "$c" "$v" "$SPAWNS"
        rec sentrypreempt "$c" "$v" gv "$c" "${MNT[@]}" "$IMAGE" "$B" reg "$c" "$v"
      done
    done
  done
  SENV=(env -u GODEBUG)
  for ((r = 1; r <= REPS; r++)); do
    rec sentrypreempt host default "$B" spawn host default "$SPAWNS"
    rec sentrypreempt host default "$B" reg host default
  done
fi

# ---------------------------------------------------------------- gopreempt
if has gopreempt; then
  sec "gopreempt: GODEBUG=asyncpreemptoff=1 in the guest on a cold go build"
  if [ -n "${GO_BIN:-}" ] && [ -n "${TOOL_MOUNT:-}" ]; then
    GOB='set -e; h=$(mktemp -d); cd "$h"; printf "package main\nimport \"fmt\"\nfunc main(){ fmt.Println(1) }\n" > m.go
s=$(date +%s%N); GOCACHE="$h/cache" GOTOOLCHAIN=local GOPROXY=off HOME="$h" "$GOEXE" build -o m m.go; e=$(date +%s%N)
printf "R\t%s\t%s\tgo_build_cold_ms\t%d\t\n" "$C" "$L" $(( (e - s) / 1000000 )); rm -rf "$h"'
    for ((r = 1; r <= REPS; r++)); do
      for v in default nopreempt; do
        g=(); [ "$v" = nopreempt ] && g=(GODEBUG=asyncpreemptoff=1)
        rec gopreempt host "$v" env -u GODEBUG "${g[@]}" C=host L="$v" GOEXE="$GO_BIN" bash -c "$GOB"
        for c in $CASES; do
          ge=(); [ "$v" = nopreempt ] && ge=(-e GODEBUG=asyncpreemptoff=1)
          rec gopreempt "$c" "$v" gv "$c" "${ge[@]}" -e C="$c" -e L="$v" -e GOEXE="$GO_BIN" \
            -v "$TOOL_MOUNT:$TOOL_MOUNT:ro" "$IMAGE" bash -c "$GOB"
        done
      done
    done
  else
    echo "  skipped: set GO_BIN and TOOL_MOUNT (as for phase5)"
  fi
fi

# ---------------------------------------------------------------- hugepages
# hp_rec <case> <label> <cmd...>: rec under hugepages, plus the peak host-wide
# ShmemHugePages (MiB) during the run. Host-wide, so other programs that use
# shmem huge pages add noise; the off runs show that baseline.
hp_rec() {
  local c=$1 l=$2; shift 2
  local f=$WD/hp.$BASHPID sp
  ( mx=0; while :; do v=$(awk '/^ShmemHugePages/{print $2}' /proc/meminfo); [ "$v" -gt "$mx" ] && { mx=$v; echo "$mx" >"$f"; }; sleep 0.1; done ) &
  sp=$!
  rec hugepages "$c" "$l" "$@"
  kill "$sp" 2>/dev/null; wait "$sp" 2>/dev/null
  printf 'R\thugepages\t%s\t%s\tshmem_huge_peak_mb\t%d\t\n' "$c" "$l" $(( $(cat "$f" 2>/dev/null || echo 0) / 1024 )) | tee -a "$RES"
  rm -f "$f"
}
if has hugepages; then
  sh=$(sed -n 's/.*\[\(.*\)\].*/\1/p' /sys/kernel/mm/transparent_hugepage/shmem_enabled)
  sec "hugepages: GVX_HUGEPAGES=off vs on (host shmem_enabled=$sh)"
  case $sh in
    advise|within_size|always|force) ;;
    *) echo "  note: shmem_enabled=$sh, so on and off should match (a control run)" ;;
  esac
  HPGO='set -e; h=$(mktemp -d); cd "$h"; printf "package main\nimport \"fmt\"\nfunc main(){ fmt.Println(1) }\n" > m.go
s=$(date +%s%N); GOCACHE="$h/cache" GOTOOLCHAIN=local GOPROXY=off HOME="$h" "$GOEXE" build -o m m.go; e=$(date +%s%N)
printf "R\t%s\t%s\tgo_build_cold_ms\t%d\t\n" "$C" "$L" $(( (e - s) / 1000000 )); rm -rf "$h"'
  SAMPLE=1
  for ((r = 1; r <= REPS; r++)); do
    for c in $CASES; do
      for v in off on; do
        SENV=(env -u GODEBUG GVX_HUGEPAGES=$v)
        SAMPLE=0  # the sampler adds about 200 ms to a 40 ms start
        for ((i = 1; i <= STARTS; i++)); do
          rec hugepages "$c" "$v-start" gv "$c" "$IMAGE" /bin/true
        done 2>&1 | grep -v $'\trc\t0\t'
        SAMPLE=1
        hp_rec "$c" "$v" gv "$c" "${MNT[@]}" "$IMAGE" "$B" alloc "$c" "$v" "$SIZE_MB"
        hp_rec "$c" "$v-spawn" gv "$c" "${MNT[@]}" "$IMAGE" "$B" spawn "$c" "$v" "$SPAWNS"
        if [ -n "${GO_BIN:-}" ] && [ -n "${TOOL_MOUNT:-}" ]; then
          hp_rec "$c" "$v-gobuild" gv "$c" -e C="$c" -e L="$v" -e GOEXE="$GO_BIN" \
            -v "$TOOL_MOUNT:$TOOL_MOUNT:ro" "$IMAGE" bash -c "$HPGO"
        fi
      done
    done
  done
  SENV=(env -u GODEBUG)
  SAMPLE=0
  for ((r = 1; r <= REPS; r++)); do
    rec hugepages host default "$B" alloc host default "$SIZE_MB"
  done
  [ -n "${GO_BIN:-}" ] && [ -n "${TOOL_MOUNT:-}" ] || echo "  go build skipped: set GO_BIN and TOOL_MOUNT (as for phase5)"
fi

# ---------------------------------------------------------------- summary
# med <section> <case> <label> <metric>: median of the recorded values, or "".
med() {
  awk -F'\t' -v s="$1" -v c="$2" -v l="$3" -v m="$4" '$1=="R" && $2==s && $3==c && $4==l && $5==m {print $6}' "$RES" |
    sort -g | awk '{a[NR]=$1} END{if (NR) print a[int((NR+1)/2)]}'
}
ratio() { awk -v a="$1" -v b="$2" 'BEGIN{if (a=="" || b=="" || b+0==0) print "n/a"; else printf "%.2f", a/b}'; }
pct() { awk -v a="$1" -v b="$2" 'BEGIN{if (a=="" || b=="" || b+0==0) print "n/a"; else printf "%+.1f%%", (a-b)/b*100}'; }

sec "medians (section, case, label, metric, median, n)"
awk -F'\t' '$1=="R" && $5!="rc" {print $2"\t"$3"\t"$4"\t"$5"\t"$6}' "$RES" | sort -t$'\t' -k1,4 -k5,5g |
  awk -F'\t' '{k=$1"\t"$2"\t"$3"\t"$4} k!=pk && NR>1 {print pk"\t"v[int((n+1)/2)]"\t"n; n=0} {n++; v[n]=$5; pk=k} END{if (NR) print pk"\t"v[int((n+1)/2)]"\t"n}' |
  awk -F'\t' '{printf "%-14s %-8s %-20s %-18s %12s %3s\n", $1, $2, $3, $4, $5, $6}'

sec "verdicts"
if has sysfs; then
  sh=$(awk -F'\t' '$2=="sysfs" && $5=="shmem_enabled"{print $6}' "$RES")
  df=$(awk -F'\t' '$2=="sysfs" && $5=="defrag"{print $6}' "$RES")
  case $sh in
    advise|within_size|always|force) echo "WIN 2 possible: shmem_enabled=$sh, defrag=$df. With defrag madvise or defer+madvise, huge page faults may stall in direct compaction; compare per rep in the hugepages section." ;;
    *) echo "WIN 2 blocked on this host: shmem_enabled=$sh (needs advise or better, an admin setting), defrag=$df." ;;
  esac
fi
if has mmap; then
  chunks=$((SIZE_MB * 16))
  for c in $CASES; do
    for order in seq rand; do
      hf=$(med mmap "$c" "hostfs-share-$order" first_ms)
      hr=$(med mmap "$c" "hostfs-share-$order" remap_ms)
      tf=$(med mmap "$c" "tmpfs-$order" first_ms)
      ho=$(med mmap host "share-$order" first_ms)
      per=$(awk -v f="$hf" -v r="$hr" -v n="$chunks" 'BEGIN{if (f=="" || r=="") print "n/a"; else printf "%.1f", r*1000/n}')
      echo "WIN 1 mmap $c $order: hostfs first touch ${hf:-n/a} ms, tmpfs proxy ${tf:-n/a} ms ($(ratio "$hf" "$tf")x), host ${ho:-n/a} ms ($(ratio "$hf" "$ho")x); about $per us per 64 KiB chunk even when cached (remap ${hr:-n/a} ms)"
      if [ "$order" = seq ]; then eval "PER_$c=\$per"; fi
      if [ -n "$LWD" ]; then
        lf=$(med mmap "$c" "hostfs-local-$order" first_ms); lh=$(med mmap host "local-$order" first_ms)
        echo "  local disk: hostfs ${lf:-n/a} ms, host ${lh:-n/a} ms ($(ratio "$lf" "$lh")x)"
      fi
    done
    hf=$(med mmap "$c" hostfs-share-seq first_ms); tf=$(med mmap "$c" tmpfs-seq first_ms)
    awk -v h="$hf" -v t="$tf" -v c="$c" -v sz="$SIZE_MB" 'BEGIN{if (h=="" || t=="") exit; if (h/t >= 1.5) printf "  -> CONFIRMED on %s: direct mapping could save about %.0f ms per %s MiB touched\n", c, h-t, sz; else printf "  -> NOT CONFIRMED on %s: hostfs is within 1.5x of the tmpfs proxy\n", c}'
  done
fi
if has memlimit; then
  for c in $CASES host; do
    mr=$(med memlimit "$c" mapped rc); ar=$(med memlimit "$c" anon rc)
    [ -z "$mr" ] && continue
    if [ "$ar" = 0 ]; then v="INCONCLUSIVE: the anon control passed, so the limit is not enforced"
    elif [ "$mr" = 0 ]; then v="mapped file not counted against the limit"
    else v="CONFIRMED: the mapped file counts against the limit (anon fails too, as expected)"; fi
    echo "WIN 1 memory $c: mapped rc=$mr, anon rc=$ar -> $v"
  done
fi
if has mapcount && [ "$BIG_GB" -gt 0 ]; then
  lim=$(cat /proc/sys/vm/max_map_count)
  for c in host $CASES; do
    mm=$(med mapcount "$c" big maps_max); rc=$(med mapcount "$c" big rc); un=$(med mapcount "$c" big maps_unreadable)
    tg=$(med mapcount "$c" big touched_gb)
    [ -z "$rc" ] && continue
    v="ok"
    [ "$rc" != 0 ] && v="FAILED after ${tg:-0} GiB"
    awk -v m="${mm:-0}" -v l="$lim" 'BEGIN{exit !(m > l/2)}' && v="$v; host mappings above half of max_map_count"
    echo "WIN 1 mapcount $c: ${BIG_GB} GiB, rc=$rc, peak host mappings ${mm:-n/a} (limit $lim, unreadable processes ${un:-0}) -> $v"
  done
fi
if has torch; then
  hi1=$(med torch host import1 import_ms); hi2=$(med torch host import2 import_ms); rss=$(med torch host import1 so_rss_mb)
  for c in $CASES; do
    i1=$(med torch "$c" import1 import_ms); i2=$(med torch "$c" import2 import_ms)
    [ -z "$i1" ] && continue
    v=PER_$c; per=${!v:-}
    awk -v i1="$i1" -v i2="$i2" -v h1="$hi1" -v h2="$hi2" -v rss="$rss" -v per="$per" -v c="$c" 'BEGIN{
      printf "WIN 1 torch %s: import %.0f / %.0f ms (cold / warm chunks), host %.0f / %.0f ms; gap %.0f ms\n", c, i1, i2, h1, h2, i1-h1
      if (rss != "" && per != "" && per != "n/a") {
        est = rss*16*per/1000
        printf "  .so pages touched on the host %.0f MiB; at %.1f us per chunk the fill is about %.0f ms (%.0f%% of the gap)\n", rss, per, est, (i1>h1 ? est/(i1-h1)*100 : 0)
      }
      printf "  cold minus warm in gvx %.0f ms vs %.0f ms on the host\n", i1-i2, h1-h2 }'
  done
fi
if has sentrypreempt; then
  for c in $CASES; do
    s0=$(med sentrypreempt "$c" default-start wall_ms); s1=$(med sentrypreempt "$c" nopreempt-start wall_ms)
    p0=$(med sentrypreempt "$c" default spawn_us); p1=$(med sentrypreempt "$c" nopreempt spawn_us)
    r0=$(med sentrypreempt "$c" default reg_ms); r1=$(med sentrypreempt "$c" nopreempt reg_ms)
    echo "EXP 1 Sentry asyncpreemptoff $c: start ${s0:-n/a} -> ${s1:-n/a} ms ($(pct "$s1" "$s0")); program start ${p0:-n/a} -> ${p1:-n/a} us ($(pct "$p1" "$p0")); reg ${r0:-n/a} -> ${r1:-n/a} ms ($(pct "$r1" "$r0"))"
  done
  echo "  host: program start $(med sentrypreempt host default spawn_us) us, reg $(med sentrypreempt host default reg_ms) ms"
fi
if has gopreempt; then
  for c in host $CASES; do
    g0=$(med gopreempt "$c" default go_build_cold_ms); g1=$(med gopreempt "$c" nopreempt go_build_cold_ms)
    [ -z "$g0" ] && continue
    echo "EXP 2 guest asyncpreemptoff $c: cold go build ${g0} -> ${g1:-n/a} ms ($(pct "$g1" "$g0"))"
  done
fi

if has hugepages; then
  for c in $CASES; do
    ha=$(med hugepages "$c" on shmem_huge_peak_mb); hb=$(med hugepages "$c" off shmem_huge_peak_mb)
    echo "WIN 2 $c: shmem huge pages peak off ${hb:-n/a} MiB, on ${ha:-n/a} MiB$( [ "${ha:-0}" -le "${hb:-0}" ] && echo ' (on did not use huge pages: check shmem_enabled and the gvx build)')"
    for m in -start:wall_ms :alloc_ms -spawn:spawn_us -gobuild:go_build_cold_ms; do
      sfx=${m%%:*}; met=${m#*:}
      a=$(med hugepages "$c" "on$sfx" "$met"); b=$(med hugepages "$c" "off$sfx" "$met")
      [ -n "$a$b" ] && echo "  ${sfx#-}${sfx:+ }$met: off ${b:-n/a}, on ${a:-n/a} ($(pct "$a" "$b"))"
    done
    a=$(med hugepages "$c" on shmem_max_mb); b=$(med hugepages "$c" off shmem_max_mb)
    echo "  memory cost: sandbox RssShmem peak off ${b:-n/a} MiB, on ${a:-n/a} MiB ($(pct "$a" "$b"))"
  done
  echo "  host alloc: $(med hugepages host default alloc_ms) ms"
fi
