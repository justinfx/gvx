#!/usr/bin/env bash
# Phase 3b: find where warm `run true` startup changed between builds.
#
# Builds rungvx from each ref in REFS (git archive, into eval/bin/bisect-*),
# then times N warm `run true` per ref and backend. Refs that lack the KVM
# backend only run systrap. Refs are fetched from the fork and upstream first.
#
# Optional env: N (default 30), REFS (default below), IMAGE from site.env.
#
# Output rows:
#   S ref backend n=.. min p50 p95 max

set -u
. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need IMAGE
ROOT=$(cd "$EVAL_DIR/.." && pwd)
N=${N:-30}
UP=https://github.com/gfire-sigs/gvx
git -C "$ROOT" fetch -q --tags origin || true
git -C "$ROOT" fetch -q "$UP" main:refs/remotes/upstream-bisect/main || true

# A ref ending in "+nomap" is built with forceMappingEntireAddressSpace left
# false in pkg/sentry/platform/kvm/machine_nocgo_xplat.go: a measurement-only
# build (pre-lockdown helpers may die from the seccomp mmap trap).
# Default: old eval (v0.34), current eval (v0.35), and v0.35 without the
# full address-space mapping.
REFS=${REFS:-"eval34=eval-v34 eval35=origin/eval nomap=origin/eval+nomap"}

now_ms() { date +%s%3N; }
stats() { sort -n | awk -v t="$1" '{a[NR]=$1} END {printf "S\t%s\tn=%d\tmin=%d\tp50=%d\tp95=%d\tmax=%d\n", t, NR, a[1], a[int((NR+1)/2)], a[int(NR*0.95+0.5)], a[NR]}'; }

for spec in $REFS; do
  name=${spec%%=*}; ref=${spec#*=}; nomap=0
  case $ref in *+nomap) ref=${ref%+nomap}; nomap=1 ;; esac
  commit=$(git -C "$ROOT" rev-parse -q --verify "$ref^{commit}") || { echo "skip $name: $ref missing"; continue; }
  src="$EVAL_DIR/bin/bisect-src-$name"; bin="$EVAL_DIR/bin/bisect-$name"
  rm -rf "$src"; mkdir -p "$src"
  git -C "$ROOT" archive "$commit" | tar -x -C "$src"
  if [ "$nomap" = 1 ]; then
    f="$src/pkg/sentry/platform/kvm/machine_nocgo_xplat.go"
    grep -q 'forceMappingEntireAddressSpace = true' "$f" 2>/dev/null || { echo "skip $name: mapping line not found"; rm -rf "$src"; continue; }
    sed -i 's/forceMappingEntireAddressSpace = true/forceMappingEntireAddressSpace = false/' "$f"
  fi
  ( cd "$src" && CGO_ENABLED=0 go build -o "$bin" ./cmd/rungvx ) || { echo "skip $name: build failed"; rm -rf "$src"; continue; }
  rm -rf "$src"
  echo "built $name $ref ${commit:0:8}"
  for be in systrap kvm; do
    "$bin" run --backend="$be" "$IMAGE" true </dev/null >/dev/null 2>&1 || { echo "  $name $be: not supported"; continue; }
    for _ in $(seq "$N"); do
      s=$(now_ms); "$bin" run --backend="$be" "$IMAGE" true </dev/null >/dev/null 2>&1; e=$(now_ms)
      echo $((e - s))
    done | stats "$name $be"
  done
done
