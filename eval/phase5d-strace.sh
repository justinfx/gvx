#!/usr/bin/env bash
# Phase 5d: host syscalls per guest file operation, under strace.
#
# Runs a python3 loop of N guest operations inside rungvx, traced with
# `strace -f -c`, and again with N=0. The difference divided by N is the
# number of host syscalls the gvx process makes per guest operation, by
# syscall name. The host runtime gives the native baseline (python's own
# syscalls). Run with the KVM backend: under systrap, strace also follows
# the stub processes and the counts mix guest and Sentry syscalls.
#
# Modes:
#   list    os.listdir once on the flat directory of N files (per entry)
#   scandir os.scandir + lstat of each entry, as phase5c scandir (per entry)
#   lstat   os.lstat on N existing files in a flat directory
#   walk    os.walk + lstat of every entry under $WALK_ROOT (read only), once
#   create  open(O_CREAT|O_WRONLY), close
#   unlink  unlink the files left by create
#
# Each R row also gives the host syscall time per op (strace -c seconds),
# and each T row the guest wall time per op, traced and untraced.
# STRACE_WALL=1 times syscalls in wall time (strace -w), so time a syscall
# spends asleep in the kernel counts too; the default is CPU time.
# MODES picks the modes (default: create list scandir lstat unlink walk).
# SYNC_BEFORE=1 runs sync between create and the listing modes.
# WARMUP=1 runs the runtime once with an empty loop between them.
# HOST_PASS=1 runs one host python scandir between them (H row).
# SUBDIR=1 lists a subdirectory of the mount instead of its root.
#
# For walk, N is the number of entries visited (counted in the guest).
# Writes only in a fresh directory under the tmp allocation, removed at exit.
#
# Usage:
#   ./phase5d-strace.sh 2>&1 | tee results/phase5d-<tag>.txt
#   N=2000 RUNTIMES="host gvx gvx-patched" MIN=0.05 ./phase5d-strace.sh

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need RUNGVX IMAGE SAFE_TMP NO_WRITE_PREFIX WALK_ROOT TOOL_MOUNT
N=${N:-2000}
MIN=${MIN:-0.05}
RUNTIMES=${RUNTIMES:-host gvx gvx-patched}
command -v strace >/dev/null || { echo "FATAL: strace not found"; exit 1; }

SAFE_REAL=$(realpath -e "$SAFE_TMP") || { echo "FATAL: $SAFE_TMP missing"; exit 1; }
case "$SAFE_REAL" in "$NO_WRITE_PREFIX"/*) echo "FATAL: SAFE_TMP resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
WD="$SAFE_REAL/p5d-$(hostname -s)-$$"
case "$(realpath -m "$WD")" in "$SAFE_REAL"/*) ;; *) echo "FATAL: unsafe WD"; exit 1 ;; esac
mkdir "$WD" || exit 1
trap 'rm -rf -- "$WD"' EXIT

# The loop, run with python3 in every runtime. Args: mode dir n.
# Prints the number of operations done.
LOOP='import os, sys, time
mode, d, n = sys.argv[1], sys.argv[2], int(sys.argv[3])
done = 0
t0 = time.monotonic()
if mode == "scandir":
    if n:
        for e in os.scandir(d):
            e.stat(follow_symlinks=False)
            done += 1
elif mode == "list":
    if n:
        done = len(os.listdir(d))
elif mode == "walk":
    if n:
        for root, dirs, files in os.walk(d):
            for e in dirs + files:
                os.lstat(os.path.join(root, e))
                done += 1
else:
    fl = os.O_CREAT | os.O_WRONLY
    for i in range(n):
        p = os.path.join(d, "f%06d" % i)
        if mode == "lstat":
            os.lstat(p)
        elif mode == "unlink":
            os.unlink(p)
        else:
            os.close(os.open(p, fl, 0o644))
        done += 1
print("ops", done)
print("wall_us", int((time.monotonic() - t0) * 1e6))'

run_cmd() { # runtime -> command words on stdout, one per line
  # Only $WD/<runtime> is mounted writable; $WALK_ROOT is reached read only
  # through $TOOL_MOUNT.
  local rt=$1 d="$WD/$1"
  case $rt in
    host) printf '%s\n' python3 ;;
    gvx) printf '%s\n' "$RUNGVX" run -net=none -v "$TOOL_MOUNT:$TOOL_MOUNT:ro" -v "$d:$d" "$IMAGE" python3 ;;
    gvx-patched)
      # NO_TOOL=1 leaves out the read-only tool mount (walk needs it).
      local tool=(--mount "type=bind,src=$TOOL_MOUNT,dst=$TOOL_MOUNT,readonly,symlinks=host,perms=host")
      [ "${NO_TOOL:-0}" = 1 ] && tool=()
      printf '%s\n' "$RUNGVX" run -net=none --user=host --umask host "${tool[@]}" \
      --mount "type=bind,src=$d,dst=$d,symlinks=host,perms=host" "$IMAGE" python3 ;;
  esac
}

# trace runtime mode path n -> "syscall calls" lines, plus "_ops <count>"
trace() {
  local rt=$1 mode=$2 d=$3 n=$4 out cmd
  out=$(mktemp "$WD/.strace.XXXXXX")
  mapfile -t cmd < <(run_cmd "$rt")
  local res ops wall
  res=$(strace -f -c ${STRACE_WALL:+-w} -o "$out" "${cmd[@]}" -c "$LOOP" "$mode" "$d" "$n" </dev/null 2>&1)
  ops=$(awk '$1 == "ops" { print $2 }' <<<"$res")
  wall=$(awk '$1 == "wall_us" { print $2 }' <<<"$res")
  [ -n "$ops" ] || echo "WARN: $rt $mode n=$n: loop printed no op count" >&2
  echo "_ops ${ops:-0} ${wall:-0}"
  # strace -c rows: % time, seconds, usecs/call, calls, [errors], syscall
  awk '$1 ~ /^[0-9.]+$/ && $NF != "total" && NF >= 5 { printf "%s %s %.0f\n", $NF, $4, $2 * 1e6 }' "$out"
  rm -f -- "$out"
}

# untraced runtime mode path n -> guest wall microseconds of the loop
# NFSSTAT=1 also prints, on stderr, an N row with the host-wide NFSv3 call
# deltas (/proc/net/rpc/nfs) over the run.
proc3() { awk '$1 == "proc3" { print $4, $6, $7, $19, $20 }' /proc/net/rpc/nfs; }
untraced() {
  local cmd a b
  mapfile -t cmd < <(run_cmd "$1")
  [ "${NFSSTAT:-0}" = 1 ] && a=$(proc3)
  "${cmd[@]}" -c "$LOOP" "$2" "$3" "$4" </dev/null 2>&1 | awk '$1 == "wall_us" { print $2 }'
  if [ "${NFSSTAT:-0}" = 1 ]; then
    b=$(proc3)
    awk -v rt="$1" -v m="$2" -v a="$a" -v b="$b" 'BEGIN { split(a, x); split(b, y)
      printf "N\t%s\t%s\tgetattr=%d\tlookup=%d\taccess=%d\treaddir=%d\treaddirplus=%d\n", rt, m,
        y[1] - x[1], y[2] - x[2], y[3] - x[3], y[4] - x[4], y[5] - x[5] }' >&2
  fi
}

# report runtime mode base main [untraced_us] -> per-op rows above MIN
report() {
  local rt=$1 mode=$2 base=$3 main=$4 plain=${5:-0} ops wall
  ops=$(awk '$1 == "_ops" { print $2 }' <<<"$main")
  wall=$(awk '$1 == "_ops" { print $3 }' <<<"$main")
  [ "${ops:-0}" -gt 0 ] || { echo "WARN: $rt $mode: no ops"; return; }
  join -a1 -a2 -e0 -o 0,1.2,2.2,1.3,2.3 <(grep -v '^_ops' <<<"$main" | sort) <(grep -v '^_ops' <<<"$base" | sort) |
    awk -v rt="$rt" -v m="$mode" -v n="$ops" -v min="$MIN" -v wall="$wall" -v plain="$plain" '
      NF == 5 { d = ($2 - $3) / n; u = ($4 - $5) / n; tot += d; tu += u
        if (d >= min || d <= -min) printf "R\t%s\t%s\t%s\t%.2f\t%.1f\n", rt, m, $1, d, u }
      END { printf "T\t%s\t%s\tops=%d\t%.2f\t%.1f\twall_traced=%.1f\twall=%.1f\n", rt, m, n, tot, tu, wall / n, plain / n }'
}

case "$WALK_ROOT" in "$TOOL_MOUNT"/*) ;; *) echo "FATAL: WALK_ROOT must be under TOOL_MOUNT"; exit 1 ;; esac
echo "WD=$WD N=$N MIN=$MIN RUNTIMES=$RUNTIMES WALK_ROOT=$WALK_ROOT"
strace -V | head -1
echo "Columns: R runtime mode syscall per_op us_per_op (N run minus N=0 run, divided by ops; |per_op| >= MIN)"
echo "         T runtime mode ops syscalls_per_op syscall_us_per_op wall_traced=us/op wall=us/op (guest loop, untraced)"
echo "         W runtime mode first=us/op again=us/op (untraced, before and after the traced run)"
echo "         syscall us is strace -c time summed over threads; wall is the guest loop only"

MODES=${MODES:-create list scandir lstat unlink walk}
has() { [[ " $MODES " == *" $1 "* ]]; }
for rt in $RUNTIMES; do
  d="$WD/$rt"; mkdir "$d"
  # SUBDIR=1 runs the loops in $d/sub, so the mount root holds one entry and
  # the startup sweep does not read the listed directory.
  ld=$d
  [ "${SUBDIR:-0}" = 1 ] && { ld=$d/sub; mkdir "$ld"; }
  base=$(trace "$rt" create "$ld" 0)
  # The other modes need the files, so create always runs.
  main=$(trace "$rt" create "$ld" "$N")
  has create && report "$rt" create "$base" "$main"
  # SYNC_BEFORE=1 flushes dirty host pages before the listing modes, to test
  # whether the first stat of each file waits on writeback.
  [ "${SYNC_BEFORE:-0}" = 1 ] && sync
  # HOST_PASS=1 runs the scandir loop once with host python over the files
  # the runtime created, and prints its cost: does a host pass clear the cold
  # cost, and do the host stats pay it themselves?
  if [ "${HOST_PASS:-0}" = 1 ]; then
    hp=$(python3 -c "$LOOP" scandir "$ld" "$N" | awk '$1 == "ops" { n = $2 } $1 == "wall_us" { w = $2 } END { if (n) printf "%.1f", w / n }')
    printf 'H\t%s\thost_pass=%s\n' "$rt" "$hp"
  fi
  # WARMUP=1 starts the runtime once with an empty loop before the listing
  # modes, so the cold run no longer follows create directly.
  if [ "${WARMUP:-0}" = 1 ]; then
    mapfile -t wcmd < <(run_cmd "$rt")
    "${wcmd[@]}" -c "$LOOP" scandir "$ld" 0 </dev/null >/dev/null 2>&1
  fi
  for m in list scandir lstat; do
    has "$m" || continue
    # TRACE_FIRST=1 traces the cold run instead of the second one.
    if [ "${TRACE_FIRST:-0}" = 1 ]; then
      main=$(trace "$rt" "$m" "$ld" "$N")
      plain=$(untraced "$rt" "$m" "$ld" "$N")
    else
      plain=$(untraced "$rt" "$m" "$ld" "$N")
      main=$(trace "$rt" "$m" "$ld" "$N")
    fi
    report "$rt" "$m" "$base" "$main" "$plain"
    # A second untraced run after the traced one: the first pays for state
    # the earlier runs left cold, the second shows the warm cost.
    again=$(untraced "$rt" "$m" "$ld" "$N")
    awk -v rt="$rt" -v m="$m" -v a="$plain" -v b="$again" -v n="$N" \
      'BEGIN { printf "W\t%s\t%s\tfirst=%.1f\tagain=%.1f\n", rt, m, a / n, b / n }'
  done
  if has unlink; then
    main=$(trace "$rt" unlink "$ld" "$N")
    report "$rt" unlink "$base" "$main"
  fi
  if has walk; then
    base=$(trace "$rt" walk "$WALK_ROOT" 0)
    main=$(trace "$rt" walk "$WALK_ROOT" 1)
    report "$rt" walk "$base" "$main"
  fi
done

# DETAIL=1: group the statx/openat2/unlinkat calls of a DETAIL_N-op create,
# lstat and unlink in each gvx runtime by fd, name pattern and flags, so a
# per-op call shows up as a count near DETAIL_N.
if [ "${DETAIL:-0}" = 1 ]; then
  dn=${DETAIL_N:-2000}
  for rt in $RUNTIMES; do
    [ "$rt" = host ] && continue
    d="$WD/$rt"
    for mode in create lstat unlink; do
      out=$(mktemp "$WD/.strace.XXXXXX")
      mapfile -t cmd < <(run_cmd "$rt")
      strace -f ${STACK_FD:+-k} -e trace=statx,newfstatat,openat2,unlinkat -o "$out" "${cmd[@]}" -c "$LOOP" "$mode" "$d" "$dn" </dev/null >/dev/null 2>&1
      echo "=== D $rt $mode n=$dn: count call(fd, name, flags) = result ==="
      sed -E -e "s#$d#<d>#g" -e "s#$WD#<wd>#g" -e 's/^[0-9]+ +//' -e 's/f[0-9]{6}/fN/g' \
        -e 's/\{stx_mask.*\) = /{...}) = /; s/0x[0-9a-f]+/ADDR/g; s/= [0-9]+$/= OK/' "$out" |
        grep -E '^(statx|newfstatat|openat2|unlinkat)\(' | sort | uniq -c | sort -rn | head -15
      if [ -n "${STACK_FD:-}" ]; then
        echo "--- first stack of statx($STACK_FD, \"f...\") ---"
        awk -v fd="$STACK_FD" '/^[0-9]+ / { if (shown) exit; p = index($0, "statx(" fd ", \"f") > 0; if (p) shown = 1 } p' "$out" |
          sed -E 's/^ > [^(]*\(/  /; s/\+0x[0-9a-f]+\) \[0x[0-9a-f]+\]$//' | grep -v 'runtime\.\|syscall\.' | head -30
      fi
      rm -f -- "$out"
    done
  done
fi

# STACK_CALL=<syscall>: run DETAIL_N ops of each mode in STACK_MODES (default
# create) per gvx runtime under strace -k for that one syscall, and print the
# most common call stacks (innermost 8 frames outside the syscall wrappers).
if [ -n "${STACK_CALL:-}" ]; then
  dn=${DETAIL_N:-200}
  for rt in $RUNTIMES; do
    [ "$rt" = host ] && continue
    d="$WD/$rt"
    for mode in ${STACK_MODES:-create}; do
      out=$(mktemp "$WD/.strace.XXXXXX")
      mapfile -t cmd < <(run_cmd "$rt")
      strace -f -k -e trace="$STACK_CALL" -o "$out" "${cmd[@]}" -c "$LOOP" "$mode" "$d" "$dn" </dev/null >/dev/null 2>&1
      echo "=== S $rt $mode n=$dn $STACK_CALL: count stack ==="
      awk '
        /^[0-9]+ / { if (st != "") c[st]++; st = ""; k = 0; next }
        /^ > / {
          f = $0; sub(/^ > [^(]*\(/, "", f); sub(/\+0x[0-9a-f]+\).*$/, "", f)
          if (f ~ /^(internal\/runtime\/syscall|syscall\.|runtime\.(usleep|futex|nanosleep|osyield))/) next
          if (k < 8) { st = st (k ? " < " : "") f; k++ }
        }
        END { if (st != "") c[st]++; for (s in c) print c[s] "\t" s }' "$out" | sort -rn | head -8
      rm -f -- "$out"
    done
  done
fi
