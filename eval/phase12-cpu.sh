#!/usr/bin/env bash
# Phase 12: CPU-bound work on the host, systrap and KVM. The demo measured a
# Python loop at 1.3x the host on KVM and about 1.0x on systrap. This times
# each kernel inside the process (so sandbox and interpreter startup are
# excluded) to tell which kind of CPU work KVM slows down:
#   reg    integer arithmetic in registers, no memory traffic
#   seq    sequential reads over a 512 MiB array (TLB friendly)
#   rand   random reads over the same array (TLB-miss heavy)
#   fault  allocate and touch 1 GiB of fresh memory (page faults)
#   py     the demo's Python loop, timed inside Python
# A wall-clock time of the whole Python run is also recorded (py_wall), to
# compare with the demo's number.
#
# Writes only in a fresh directory under SAFE_TMP, mounted read only into the
# sandbox at the same path, and removed on exit.
#
# Usage:
#   ./phase12-cpu.sh 2>&1 | tee phase12.txt
#
# Optional env: REPS (default 3)

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need RUNGVX IMAGE SAFE_TMP NO_WRITE_PREFIX
REPS=${REPS:-3}
command -v go >/dev/null || { [ -n "${GO_BIN:-}" ] && export PATH="$(dirname "$GO_BIN"):$PATH"; }
command -v go >/dev/null || { echo "FATAL: go not found; put it on PATH or set GO_BIN"; exit 1; }

SAFE_REAL=$(realpath -e "$SAFE_TMP") || { echo "FATAL: $SAFE_TMP missing"; exit 1; }
case "$SAFE_REAL" in "$NO_WRITE_PREFIX"/*) echo "FATAL: SAFE_TMP resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
WD="$SAFE_REAL/p12-$(hostname -s)-$$"
case "$(realpath -m "$WD")" in "$SAFE_REAL"/*) ;; *) echo "FATAL: unsafe WD"; exit 1 ;; esac
mkdir "$WD" || exit 1
trap 'rm -rf -- "$WD"' EXIT

cat >"$WD/cpuloop.go" <<'EOF'
package main

import (
	"fmt"
	"os"
	"time"
)

var sink uint64

func ms(t time.Time) int64 { return time.Since(t).Milliseconds() }

func main() {
	tag := os.Args[1]
	out := func(k string, t int64, extra string) { fmt.Printf("R\t%s\t%s\t%d\t%s\n", tag, k, t, extra) }

	t := time.Now()
	x := uint64(88172645463325252)
	for i := 0; i < 2_000_000_000; i++ {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
	}
	sink += x
	out("reg", ms(t), "n=2e9")

	const n = 64 << 20 // 64Mi uint64 = 512 MiB
	a := make([]uint64, n)
	for i := range a {
		a[i] = uint64(i)
	}
	t = time.Now()
	var s uint64
	for p := 0; p < 4; p++ {
		for i := range a {
			s += a[i]
		}
	}
	sink += s
	out("seq", ms(t), "512MiB x4")

	t = time.Now()
	x = 88172645463325252
	for i := 0; i < 50_000_000; i++ {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		s += a[x%n]
	}
	sink += s
	out("rand", ms(t), "n=5e7 over 512MiB")

	t = time.Now()
	b := make([]byte, 1<<30)
	for i := 0; i < len(b); i += 4096 {
		b[i] = 1
	}
	sink += uint64(b[4096])
	out("fault", ms(t), "1GiB")
}
EOF

cat >"$WD/pyloop.py" <<'EOF'
import sys, time
t = time.perf_counter()
sum(i * i for i in range(30_000_000))
print(f"R\t{sys.argv[1]}\tpy\t{int((time.perf_counter() - t) * 1000)}\tin-process", flush=True)
EOF

( cd "$WD" && CGO_ENABLED=0 GOFLAGS= go build -o cpuloop cpuloop.go ) || { echo "FATAL: go build failed"; exit 1; }

echo "image=$IMAGE reps=$REPS rungvx=$RUNGVX"
echo "host: $(nproc) cpus, thp=$(cat /sys/kernel/mm/transparent_hugepage/enabled 2>/dev/null)"
PY=/usr/bin/python3

# run_in <runtime> <cmd...>: host runs directly; systrap and kvm run in gvx
# with the work directory mounted read only at the same path.
run_in() {
  local rt=$1; shift
  case "$rt" in
    host) "$@" </dev/null ;;
    *) "$RUNGVX" run --backend="$rt" -net=none -v "$WD:$WD:ro" "$IMAGE" "$@" </dev/null ;;
  esac
}

now_ms() { echo $(( $(date +%s%N) / 1000000 )); }

for ((r = 1; r <= REPS; r++)); do
  for rt in host systrap kvm; do
    run_in "$rt" "$WD/cpuloop" "$rt" 2>&1 | grep '^R'
    s=$(now_ms)
    run_in "$rt" "$PY" "$WD/pyloop.py" "$rt" 2>&1 | grep '^R'
    printf 'R\t%s\tpy_wall\t%d\twhole run\n' "$rt" $(( $(now_ms) - s ))
  done
done | tee "$WD/results.tsv"

printf '\n=== medians (ms) and ratio to the host ===\n'
awk -F'\t' '$1=="R"{v[$3","$2]=v[$3","$2]" "$4; k[$3]=1}
  function med(s,   a,n,i,j,t){n=split(s,a," "); for(i=1;i<=n;i++)for(j=i+1;j<=n;j++)if(a[j]<a[i]){t=a[i];a[i]=a[j];a[j]=t}; return a[int((n+1)/2)]}
  END{printf "%-8s %8s %8s %8s %7s %7s\n","kernel","host","systrap","kvm","sys/h","kvm/h";
    split("reg seq rand fault py py_wall",o," ");
    for(i=1;i<=6;i++){x=o[i]; h=med(v[x",host"]); s=med(v[x",systrap"]); q=med(v[x",kvm"]);
      printf "%-8s %8d %8d %8d %7.2f %7.2f\n", x, h, s, q, (h?s/h:0), (h?q/h:0)}}' "$WD/results.tsv"
