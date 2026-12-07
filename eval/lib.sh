# Shared setup for the eval scripts. Sourced, not executed.
# Loads eval/site.env and prints the build under test.

EVAL_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
if [ -f "$EVAL_DIR/site.env" ]; then
  set -a
  . "$EVAL_DIR/site.env"
  set +a
fi
# Since v0.36 --backend=auto is systrap on Linux; the KVM wrapper keeps runs
# comparable with earlier results (auto was KVM on bare metal).
RUNGVX=${RUNGVX:-$EVAL_DIR/bin/rungvx-kvm}
# Unmodified upstream build (eval/build.sh, UPSTREAM_TAG) for side-by-side runs.
RUNGVX_UP=${RUNGVX_UP:-$EVAL_DIR/bin/rungvx-upstream}

need() {
  local v
  for v in "$@"; do
    [ -n "${!v:-}" ] || { echo "FATAL: set $v in $EVAL_DIR/site.env (see site.env.example)"; exit 1; }
  done
}

echo "eval: commit=$(git -C "$EVAL_DIR" describe --always --dirty 2>/dev/null || echo unknown) rungvx=$RUNGVX"
if [ -f "$EVAL_DIR/bin/BUILD" ]; then
  echo "eval: $(cat "$EVAL_DIR/bin/BUILD")"
fi
if [ "${EVAL_SKIP_RUNGVX_CHECK:-0}" != 1 ] && [ ! -x "$RUNGVX" ]; then
  echo "FATAL: RUNGVX is not executable: $RUNGVX (run eval/build.sh first)"
  exit 1
fi
