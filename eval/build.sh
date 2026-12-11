#!/usr/bin/env bash
# Build rungvx from this checkout into eval/bin, plus a wrapper that runs every
# sandbox with --backend=kvm.
#
# Usage: eval/build.sh
#   GO_BIN (from site.env) is used when go is not on PATH.

set -euo pipefail
EVAL_SKIP_RUNGVX_CHECK=1
. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
ROOT=$(cd "$EVAL_DIR/.." && pwd)

command -v go >/dev/null || { [ -n "${GO_BIN:-}" ] && export PATH="$(dirname "$GO_BIN"):$PATH"; }
command -v go >/dev/null || { echo "FATAL: go not found; put it on PATH or set GO_BIN"; exit 1; }
echo "go: $(command -v go) ($(go version))"

# The toolchain download that go.mod triggers must be verified against sum.golang.org.
export GOTOOLCHAIN=auto GOSUMDB=${GOSUMDB_OVERRIDE:-sum.golang.org} CGO_ENABLED=0

mkdir -p "$EVAL_DIR/bin"
( cd "$ROOT" && time go build -o "$EVAL_DIR/bin/rungvx" ./cmd/rungvx )
# bin/rungvx-gpu adds the nvproxy build tag for --gpus (phase8).
( cd "$ROOT" && go build -tags nvproxy -o "$EVAL_DIR/bin/rungvx-gpu" ./cmd/rungvx )
# bin/gvx-demo: the demo TUI (eval/demo, its own module).
( cd "$EVAL_DIR/demo" && go build -buildvcs=false -o "$EVAL_DIR/bin/gvx-demo" . )

# The wrapper finds rungvx next to itself, so the tree still works when
# another host mounts it at a different path.
cat >"$EVAL_DIR/bin/rungvx-kvm" <<'WRAP'
#!/bin/sh
d=$(dirname "$(readlink -f "$0")")
if [ "$1" = run ]; then shift; exec "$d/rungvx" run --backend=kvm "$@"; fi
exec "$d/rungvx" "$@"
WRAP
chmod +x "$EVAL_DIR/bin/rungvx-kvm"

# Both extracted trees sit inside this checkout, so Go would stamp them with
# the eval commit; -buildvcs=false keeps that misleading version out.
# UPSTREAM_TAG (default v0.36.10002026113000) is also built, unmodified, into
# bin/rungvx-upstream for side-by-side runs. Skipped when the tag is missing;
# fetch it with: git fetch origin tag <tag>.
UPSTREAM_TAG=${UPSTREAM_TAG:-v0.36.10002026113000}
if git -C "$ROOT" rev-parse -q --verify "refs/tags/$UPSTREAM_TAG" >/dev/null; then
  src="$EVAL_DIR/bin/src-upstream"
  rm -rf -- "$src"; mkdir -p "$src"
  git -C "$ROOT" archive "$UPSTREAM_TAG" | tar -x -C "$src"
  ( cd "$src" && time go build -buildvcs=false -o "$EVAL_DIR/bin/rungvx-upstream" ./cmd/rungvx )
  rm -rf -- "$src"
  echo "upstream: $UPSTREAM_TAG -> bin/rungvx-upstream ($("$EVAL_DIR/bin/rungvx-upstream" version | head -1))"
else
  echo "upstream: tag $UPSTREAM_TAG missing, bin/rungvx-upstream not built"
fi

# GPU_EXT_REF (default origin/gpu-ext, else the local gpu-ext branch) is built
# with the nvproxy extension into bin/rungvx-ext for phase8 and phase9. Skipped
# when the ref is missing; fetch it with: git fetch origin gpu-ext.
GPU_EXT_REF=${GPU_EXT_REF:-}
if [ -z "$GPU_EXT_REF" ]; then
  for r in refs/remotes/origin/gpu-ext refs/heads/gpu-ext; do
    git -C "$ROOT" rev-parse -q --verify "$r" >/dev/null && { GPU_EXT_REF=$r; break; }
  done
fi
if [ -n "$GPU_EXT_REF" ] && git -C "$ROOT" rev-parse -q --verify "$GPU_EXT_REF" >/dev/null; then
  src="$EVAL_DIR/bin/src-gpu-ext"
  rm -rf -- "$src"; mkdir -p "$src"
  git -C "$ROOT" archive "$GPU_EXT_REF" | tar -x -C "$src"
  ( cd "$src/ext" && time go build -buildvcs=false -tags ext_nvproxy,nvproxy -o "$EVAL_DIR/bin/rungvx-ext" ./cmd/rungvx )
  rm -rf -- "$src"
  echo "gpu-ext: $GPU_EXT_REF ($(git -C "$ROOT" rev-parse --short "$GPU_EXT_REF")) -> bin/rungvx-ext"
  echo "$(git -C "$ROOT" rev-parse --short "$GPU_EXT_REF")" >"$EVAL_DIR/bin/GPU_EXT_COMMIT"
else
  echo "gpu-ext: no gpu-ext ref, bin/rungvx-ext not built"
fi

desc=$(git -C "$ROOT" describe --always --dirty)
echo "built=$(date -Is) commit=$desc $("$EVAL_DIR/bin/rungvx" version | head -1)" >"$EVAL_DIR/bin/BUILD"
cat "$EVAL_DIR/bin/BUILD"

if [ -r /dev/kvm ] && [ -w /dev/kvm ]; then
  echo "/dev/kvm: read+write ok"
else
  echo "/dev/kvm: no read+write access; bin/rungvx-kvm will fail here"
fi
