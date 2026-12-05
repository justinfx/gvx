# Shared setup for the eval scripts. Sourced, not executed.
# Loads eval/site.env and prints the build under test.

EVAL_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
if [ -f "$EVAL_DIR/site.env" ]; then
  set -a
  . "$EVAL_DIR/site.env"
  set +a
fi
RUNGVX=${RUNGVX:-$EVAL_DIR/bin/rungvx}

need() {
  local v
  for v in "$@"; do
    [ -n "${!v:-}" ] || { echo "FATAL: set $v in $EVAL_DIR/site.env (see site.env.example)"; exit 1; }
  done
}

echo "eval: commit=$(git -C "$EVAL_DIR" describe --always --dirty 2>/dev/null || echo unknown) rungvx=$RUNGVX"
[ -f "$EVAL_DIR/bin/BUILD" ] && echo "eval: $(cat "$EVAL_DIR/bin/BUILD")"
