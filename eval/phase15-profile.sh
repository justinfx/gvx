#!/usr/bin/env bash
# Phase 15: where does the remaining sandbox time go? For each workload, on
# each backend and on the host:
#   time     REPS timed runs
#   strace   one run under strace -f -c inside the guest (gVisor implements
#            ptrace), using the host strace and its libraries copied into the
#            work dir, so the image needs none: per syscall count, errors and
#            time. The counts are exact; ptrace inflates the times
#   prof     one run with GVX_CPUPROFILE (a Go CPU profile of rungvx, which
#            runs the Sentry); top functions by flat and cumulative time
#   host     strace -f -c of the same command when strace is installed
# The walk warms the host NFS cache once before timing.
# Workloads (WORKLOADS, default all):
#   torch    import torch from the host python (as phase9 and phase14)
#   walk     find -printf over the torch install tree (stat of every entry)
#   gobuild  cold go build of a one-file program (needs GO_BIN and TOOL_MOUNT)
#   pyc      (opt-in) python -v bytecode cache hits, stale and unwritable caches
#
# Needs a rungvx built with GVX_CPUPROFILE (branch rungvx-cpuprofile) for the
# prof step. Writes only in a fresh directory under SAFE_TMP (checked against
# NO_WRITE_PREFIX), removed on exit; P15_KEEP_DIR (optional, must exist) keeps
# the raw profiles and traces.
#
# Usage:
#   ./phase15-profile.sh 2>&1 | tee phase15.txt
#
# Optional env: REPS (3), WORKLOADS, CASES (systrap kvm), HOST_PYTHON (python3),
# MOUNT_ROOTS, P15_TOP (30 rows per table), P15_KEEP_DIR, P15_STEPS (time strace
# prof; add procs for the GOMAXPROCS comparison), P15_PROCS (default 8 4 2;
# "default" leaves GOMAXPROCS unset).

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need RUNGVX IMAGE SAFE_TMP NO_WRITE_PREFIX
REPS=${REPS:-3}
WORKLOADS=${WORKLOADS:-"torch walk gobuild"}
HOST_PYTHON=${HOST_PYTHON:-python3}
TOP=${P15_TOP:-30}
STEPS=${P15_STEPS:-"time strace prof"}
step() { case " $STEPS " in *" $1 "*) return 0 ;; esac; return 1; }
command -v go >/dev/null || { [ -n "${GO_BIN:-}" ] && export PATH="$(dirname "$GO_BIN"):$PATH"; }
command -v go >/dev/null || { echo "FATAL: go not found (needed for go tool pprof); put it on PATH or set GO_BIN"; exit 1; }

sec() { printf '\n=== %s ===\n' "$1"; }
safe_dir() { # safe_dir <base> <name>: a fresh directory under base, never inside NO_WRITE_PREFIX
  local base d
  base=$(realpath -e "$1") || { echo "FATAL: $1 missing" >&2; return 1; }
  case "$base/" in "$NO_WRITE_PREFIX"/*) echo "FATAL: $1 resolves inside $NO_WRITE_PREFIX" >&2; return 1 ;; esac
  d="$base/$2-$(hostname -s)-$$"
  case "$(realpath -m "$d")" in "$base"/*) ;; *) echo "FATAL: unsafe dir $d" >&2; return 1 ;; esac
  mkdir "$d" && echo "$d"
}

WD=$(safe_dir "$SAFE_TMP" p15) || exit 1
trap 'rm -rf -- "$WD"' EXIT
KEEP=
[ -n "${P15_KEEP_DIR:-}" ] && { KEEP=$(safe_dir "$P15_KEEP_DIR" p15) || exit 1; }

if [ -z "${CASES:-}" ]; then
  CASES=systrap
  if [ -r /dev/kvm ] && [ -w /dev/kvm ]; then CASES="systrap kvm"; fi
fi

# ---------------------------------------------------------------- setup
PYH=$(command -v "$HOST_PYTHON") || { echo "FATAL: $HOST_PYTHON not found"; exit 1; }
read -r PREFIX TORCHDIR < <("$PYH" -c 'import sys,os,torch; print(os.path.realpath(sys.prefix), os.path.realpath(os.path.dirname(os.path.dirname(torch.__file__))))') ||
  { echo "FATAL: $HOST_PYTHON cannot import torch"; exit 1; }
WALK=$TORCHDIR/torch
read -r -a TOPS <<<"${MOUNT_ROOTS:-}"
under() { local t; for t in "${TOPS[@]}"; do case "$1/" in "$t"/*) return 0 ;; esac; done; return 1; }
for d in "$PREFIX" "$TORCHDIR" "$(dirname "$PYH")" ${TOOL_MOUNT:+"$TOOL_MOUNT"}; do under "$d" || TOPS+=("$d"); done
ENVM=(--user=host)
for t in "${TOPS[@]}"; do ENVM+=(--mount "type=bind,src=$t,dst=$t,readonly,symlinks=host"); done
for v in PATH LD_LIBRARY_PATH PYTHONPATH PYTHONHOME VIRTUAL_ENV CONDA_PREFIX; do
  [ -n "${!v:-}" ] && ENVM+=(-e "$v=${!v}")
done
ENVM+=(-e HOME=/tmp -e "USER=${USER:-$(id -un)}" -e "LOGNAME=${LOGNAME:-$(id -un)}")

# Host strace for the guest: the binary and its libraries (except the C
# library and the loader, which the image has) under $WD/st, mounted read only
# at /opt/p15st with perms=host (the work dir itself sits under a mount root
# without perms=host, where --user=host cannot read it).
ST=
if step strace && command -v strace >/dev/null; then
  mkdir -p "$WD/st/lib" && cp "$(command -v strace)" "$WD/st/strace" &&
    ldd "$(command -v strace)" | awk '/=> \//{print $3}' | grep -v -e '/libc\.so' -e '/ld-linux' |
    while read -r l; do cp -L "$l" "$WD/st/lib/"; done && ST=$WD/st
fi

# Each workload is a shell snippet run by sh -c; it prints one R line with
# its own time, so the times exclude sandbox start.
declare -A WL
WL[torch]='s=$(date +%s%N); "$PYH" -c "import torch"; e=$(date +%s%N); echo "R ms $(( (e - s) / 1000000 ))"'
WL[walk]='s=$(date +%s%N); n=$(find "$WALK" -printf "%s\n" | wc -l); e=$(date +%s%N); echo "R ms $(( (e - s) / 1000000 )) entries=$n"'
WL[gobuild]='h=$(mktemp -d); cd "$h"; printf "package main\nimport \"fmt\"\nfunc main(){ fmt.Println(1) }\n" > m.go
s=$(date +%s%N); GOCACHE="$h/cache" GOTOOLCHAIN=local GOPROXY=off HOME="$h" "$GOEXE" build -o m m.go; e=$(date +%s%N); rm -rf "$h"
echo "R ms $(( (e - s) / 1000000 ))"'
# pyc (not in the default WORKLOADS): python -v on import torch; counts
# bytecode cache hits, stale caches and failed cache writes, and names the
# first stale or unwritable file.
WL[pyc]='v=${VT:-/tmp}/p15v.txt; s=$(date +%s%N); "$PYH" -v -c "import torch" 2>"$v"; e=$(date +%s%N)
echo "R ms $(( (e - s) / 1000000 )) pyc_ok=$(grep -c " matches " "$v") stale=$(grep -c "bytecode is stale" "$v") cannot_write=$(grep -c "could not create" "$v") source_loads=$(grep -c "code object from .*\.py'"'"'$" "$v") first=$(grep -m1 -E "bytecode is stale|could not create" "$v" | tr -s " " "_")"; rm -f "$v"'
WLENV=(-e "PYH=$PYH" -e "WALK=$WALK" -e "GOEXE=${GO_BIN:-go}")

gv() { # gv <case> <workload> [env...]: one sandbox run of the workload
  local c=$1 w=$2; shift 2
  env "$@" "$RUNGVX" run --backend="$c" -net=none "${ENVM[@]}" "${WLENV[@]}" "$IMAGE" sh -c "${WL[$w]}" </dev/null
}
hostrun() { VT=$WD PYH=$PYH WALK=$WALK GOEXE=${GO_BIN:-go} sh -c "${WL[$1]}" </dev/null; }

# ---------------------------------------------------------------- info
sec "info"
echo "image=$IMAGE cases=$CASES reps=$REPS workloads=$WORKLOADS"
echo "python=$PYH torch=$TORCHDIR walk=$WALK mounts: ${TOPS[*]}"
echo "host: $(uname -r), $(nproc) cpus; $(uptime)"
for k in shmem_enabled defrag; do echo "thp $k: $(cat /sys/kernel/mm/transparent_hugepage/$k)"; done
HAVE_STRACE=0; command -v strace >/dev/null && HAVE_STRACE=1
echo "host strace: $([ $HAVE_STRACE = 1 ] && echo yes || echo 'no (host syscall tables skipped)')"
[ -n "$KEEP" ] && echo "keeping raw files in $KEEP"

sec "preflight: CPU profile on /bin/true"
for c in $CASES; do
  o=$(env GVX_CPUPROFILE="$WD/pre-$c" "$RUNGVX" run --backend="$c" -net=none "$IMAGE" /bin/true </dev/null 2>&1); rc=$?
  printf '  %-7s profile: rc=%s files=%s\n' "$c" "$rc" "$(cd "$WD" && ls -l pre-"$c".* 2>/dev/null | awk '{printf "%s:%sB ", $NF, $5}')"
  [ "$rc" = 0 ] || printf '%s\n' "$o" | grep -v 'special region\|mmio:' | tail -n 6 | sed 's/^/  | /'
done
[ "${P15_PREFLIGHT_ONLY:-0}" = 1 ] && exit 0

for w in $WORKLOADS; do
  if [ "$w" = gobuild ] && { [ -z "${GO_BIN:-}" ] || [ -z "${TOOL_MOUNT:-}" ]; }; then
    sec "$w: skipped (set GO_BIN and TOOL_MOUNT, as for phase5)"; continue
  fi
  [ -n "${WL[$w]:-}" ] || { sec "$w: unknown workload"; continue; }

  [ "$w" = walk ] && hostrun walk >/dev/null 2>&1
  if step time; then
  sec "$w: time (ms, in-guest, excludes sandbox start)"
  for ((r = 1; r <= REPS; r++)); do
    printf '  host    %s\n' "$(hostrun "$w" 2>&1 | grep '^R ' | cut -d' ' -f3-)"
    for c in $CASES; do
      printf '  %-7s %s\n' "$c" "$(gv "$c" "$w" 2>&1 | grep '^R ' | cut -d' ' -f3-)"
    done
  done
  fi

  if step procs; then
  # GOMAXPROCS for rungvx (the Sentry's Go runtime, not the guest). CPU is the
  # user+system time of rungvx and its waited children from bash's time; on
  # systrap the stub processes are not waited for, so its CPU column is low.
  # The host row is the same workload outside the sandbox, as the CPU baseline.
  sec "$w: GOMAXPROCS (in-guest ms, rungvx wall s, rungvx CPU s, CPU/wall)"
  pf=$WD/procs-$w.txt; : >"$pf"
  for ((r = 1; r <= REPS; r++)); do
    for c in host $CASES; do
      for p in ${P15_PROCS:-default 8 4 2}; do
        if [ "$c" = host ]; then
          [ "$p" = default ] || continue
          t=$( { TIMEFORMAT='T %R %U %S'; time hostrun "$w" >"$WD/po" 2>&1; } 2>&1 | grep '^T ' )
        else
          pe=(); [ "$p" = default ] || pe=(GOMAXPROCS="$p")
          t=$( { TIMEFORMAT='T %R %U %S'; time gv "$c" "$w" ${pe[@]+"${pe[@]}"} >"$WD/po" 2>&1; } 2>&1 | grep '^T ' )
        fi
        ms=$(grep '^R ' "$WD/po" | awk '{print $3}')
        read -r _ wall u s <<<"$t"
        cpu=$(awk -v u="$u" -v s="$s" 'BEGIN{printf "%.2f", u + s}')
        ratio=$(awk -v c="$cpu" -v w="$wall" 'BEGIN{printf "%.2f", (w > 0) ? c / w : 0}')
        printf '  %-7s procs=%-7s %6s ms  wall %6s  cpu %6s  cpu/wall %s\n' "$c" "$p" "${ms:-?}" "$wall" "$cpu" "$ratio"
        echo "$c $p ${ms:-0} $wall $cpu $ratio" >>"$pf"
      done
    done
  done
  echo "  medians:"
  sort -k1,1 -k2,2 "$pf" | awk '
    function med(a, n,   i, j, t) { for (i = 2; i <= n; i++) for (j = i; j > 1 && a[j-1] > a[j]; j--) { t = a[j]; a[j] = a[j-1]; a[j-1] = t }
      return (n % 2) ? a[(n + 1) / 2] : (a[n / 2] + a[n / 2 + 1]) / 2 }
    function flush() { if (k != "") printf "  %-22s %6.0f ms  wall %6.2f  cpu %6.2f  cpu/wall %.2f\n", k, med(m, n), med(w, n), med(cp, n), med(rt, n); n = 0 }
    { key = $1 " procs=" $2; if (key != k) { flush(); k = key }
      n++; m[n] = $3; w[n] = $4; cp[n] = $5; rt[n] = $6 }
    END { flush() }'
  fi

  for c in $CASES; do
    if step strace; then
    sec "$w on $c: in-guest strace -f -c (ptrace in the sandbox; counts are exact, times inflated)"
    f=$WD/strace-$w-$c.log
    if [ -z "$ST" ]; then
      echo "  skipped: no strace on the host"
    else
      env "$RUNGVX" run --backend="$c" -net=none "${ENVM[@]}" "${WLENV[@]}" --mount "type=bind,src=$ST,dst=/opt/p15st,readonly,perms=host" -e "WLSRC=${WL[$w]}" -e ST=/opt/p15st "$IMAGE" sh -c \
        'if [ -n "${LD_LIBRARY_PATH+x}" ]; then keep="LD_LIBRARY_PATH=$LD_LIBRARY_PATH"; else keep=LD_LIBRARY_PATH; fi
LD_LIBRARY_PATH="$ST/lib" "$ST/strace" -E "$keep" -f -c -S time -o /tmp/p15.st sh -c "$WLSRC" >/tmp/p15.out 2>&1; echo "===ST rc=$? $(grep "^R " /tmp/p15.out | cut -d" " -f3-)"; cat /tmp/p15.st' \
        </dev/null >"$f" 2>&1
      if grep -q '^===ST' "$f"; then
        grep '^===ST' "$f" | sed 's/^===ST /  strace /'
        sed -n '/^===ST/,$p' "$f" | sed 1d | head -n $((TOP + 2)) | sed 's/^/  /'
      else
        echo "  failed; last output lines:"; tail -n 8 "$f" | sed 's/^/  | /'
      fi
      [ -n "$KEEP" ] && gzip -c "$f" >"$KEEP/strace-$w-$c.log.gz"
    fi
    fi

    step prof || continue
    sec "$w on $c: Sentry CPU profile (GVX_CPUPROFILE)"
    p=$WD/prof-$w-$c
    gv "$c" "$w" GVX_CPUPROFILE="$p" >"$p.out" 2>&1
    grep '^R ' "$p.out" | sed 's/^R ms /  profiled run: /; s/$/ ms/'
    pf=$(ls -S "$p".[0-9]* 2>/dev/null | head -n 1)
    if [ -z "$pf" ] || [ ! -s "$pf" ]; then
      echo "  no usable profile; files: $(cd "$WD" && ls -l "$(basename "$p")".[0-9]* 2>/dev/null | awk '{print $NF" "$5" bytes"}' | tr '\n' ' ')"
      grep -v '^R ' "$p.out" | head -n 8 | sed 's/^/  | /'
    else
      echo "  -- flat"
      go tool pprof -top -nodecount="$TOP" "$pf" 2>/dev/null | sed 's/^/  /'
      echo "  -- cumulative"
      go tool pprof -top -cum -nodecount="$TOP" "$pf" 2>/dev/null | sed 's/^/  /' 
      [ -n "$KEEP" ] && cp "$pf" "$KEEP/prof-$w-$c.pb.gz"
    fi
  done

  if [ "$HAVE_STRACE" = 1 ] && step strace; then
    sec "$w on host: strace -f -c"
    PYH=$PYH WALK=$WALK GOEXE=${GO_BIN:-go} strace -f -c -S time -o "$WD/hoststrace-$w" sh -c "${WL[$w]}" </dev/null >/dev/null 2>&1
    head -n $((TOP + 2)) "$WD/hoststrace-$w" | sed 's/^/  /'
  fi
done

sec "done"
echo "Read each strace table for syscalls with large counts or errors (repeated"
echo "lookups, ENOENT path searches) and each profile for Sentry functions outside"
echo "the syscall path (faults, chunk fills, locking). Compare counts with the host."
