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
git -C "$ROOT" fetch -q origin || true
git -C "$ROOT" fetch -q "$UP" main:refs/remotes/upstream-bisect/main || true

# tag: the v0.34 base; eval: v0.34 + original PRs; pr373: maintainer's #373
# head (KVM fixes + main); main: upstream main (no KVM); next: eval-next.
REFS=${REFS:-"tag=v0.34.10002026113000 eval=origin/eval pr373=64cf38e3 main=upstream-bisect/main next=origin/eval-next"}

now_ms() { date +%s%3N; }
stats() { sort -n | awk -v t="$1" '{a[NR]=$1} END {printf "S\t%s\tn=%d\tmin=%d\tp50=%d\tp95=%d\tmax=%d\n", t, NR, a[1], a[int((NR+1)/2)], a[int(NR*0.95+0.5)], a[NR]}'; }

for spec in $REFS; do
  name=${spec%%=*}; ref=${spec#*=}
  commit=$(git -C "$ROOT" rev-parse -q --verify "$ref^{commit}") || { echo "skip $name: $ref missing"; continue; }
  src="$EVAL_DIR/bin/bisect-src-$name"; bin="$EVAL_DIR/bin/bisect-$name"
  rm -rf "$src"; mkdir -p "$src"
  git -C "$ROOT" archive "$commit" | tar -x -C "$src"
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
