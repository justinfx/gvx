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

cat >"$EVAL_DIR/bin/rungvx-kvm" <<WRAP
#!/bin/sh
if [ "\$1" = run ]; then shift; exec "$EVAL_DIR/bin/rungvx" run --backend=kvm "\$@"; fi
exec "$EVAL_DIR/bin/rungvx" "\$@"
WRAP
chmod +x "$EVAL_DIR/bin/rungvx-kvm"

desc=$(git -C "$ROOT" describe --always --dirty)
echo "built=$(date -Is) commit=$desc $("$EVAL_DIR/bin/rungvx" version | head -1)" >"$EVAL_DIR/bin/BUILD"
cat "$EVAL_DIR/bin/BUILD"

if [ -r /dev/kvm ] && [ -w /dev/kvm ]; then
  echo "/dev/kvm: read+write ok"
else
  echo "/dev/kvm: no read+write access; bin/rungvx-kvm will fail here"
fi
