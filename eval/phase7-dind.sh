#!/usr/bin/env bash
# Phase 7: Docker Engine (docker:dind) inside gvx, driven by the host docker CLI.
#
# Checks whether a job could run docker freely inside a gvx sandbox instead of
# relying on a pre-defined Docker service. Per backend case, start dockerd in
# the sandbox, then from the host CLI: docker info, docker run, docker build.
#
# Cases (CASES): "auto" (systrap since v0.36, KVM before) and "systrap" (what a pod without /dev/kvm
# would get).
#
# Optional env (site.env or command line):
#   DIND_IMAGE      dockerd image (default docker:dind)
#   DIND_RUN_IMAGE  image dockerd pulls and runs (default IMAGE)
#   DIND_FLAGS      extra rungvx flags, e.g. --host-ca-certs
#   BOOT_TIMEOUT    seconds to wait for the daemon socket (default 120)
#
# Writes only in a fresh directory under the tmp allocation: the dockerd state
# image, the forwarded socket and the build context. Removed at exit.
#
# Output rows:
#   R case check rc ms result

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need RUNGVX IMAGE SAFE_TMP NO_WRITE_PREFIX
command -v docker >/dev/null || { echo "FATAL: docker CLI not on PATH"; exit 1; }

DIND_IMAGE=${DIND_IMAGE:-docker:dind}
DIND_RUN_IMAGE=${DIND_RUN_IMAGE:-$IMAGE}
BOOT_TIMEOUT=${BOOT_TIMEOUT:-120}
CASES=${CASES:-"auto systrap"}
read -r -a EXTRA <<<"${DIND_FLAGS:-}"
# The cases pick the backend, so bypass the rungvx-kvm wrapper if RUNGVX is it.
GVX="$EVAL_DIR/bin/rungvx"; [ -x "$GVX" ] || GVX=$RUNGVX

SAFE_REAL=$(realpath -e "$SAFE_TMP") || { echo "FATAL: $SAFE_TMP missing"; exit 1; }
case "$SAFE_REAL" in "$NO_WRITE_PREFIX"/*) echo "FATAL: SAFE_TMP resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
WD="$SAFE_REAL/p7-$(hostname -s)-$$"
case "$(realpath -m "$WD")" in "$SAFE_REAL"/*) ;; *) echo "FATAL: unsafe WD"; exit 1 ;; esac
mkdir "$WD" || exit 1
MAIN_PID=$BASHPID
DPID=
cleanup() {
  [ "$BASHPID" = "$MAIN_PID" ] || return
  [ -n "$DPID" ] && kill "$DPID" 2>/dev/null && wait "$DPID" 2>/dev/null
  rm -rf -- "$WD"
}
trap cleanup EXIT

now_ms() { date +%s%3N; }
# r case check cmd... -> one R row; output trimmed to one line
r() {
  local c=$1 n=$2 s e o rc; shift 2
  s=$(now_ms); o=$("$@" </dev/null 2>&1); rc=$?; e=$(now_ms)
  printf 'R\t%s\t%s\t%s\t%s\t%s\n' "$c" "$n" "$rc" "$((e - s))" "$(printf '%s' "$o" | tr '\n' ' ' | cut -c1-160)"
}

echo "dind_image=$DIND_IMAGE run_image=$DIND_RUN_IMAGE cases=$CASES flags=${DIND_FLAGS:-}"
"$GVX" version </dev/null | head -1
docker version --format 'host docker cli {{.Client.Version}}' 2>/dev/null </dev/null

for c in $CASES; do
  CW="$WD/$c"; mkdir -p "$CW/ctx"
  SOCK="$CW/d.sock"
  B=(); [ "$c" = auto ] || B=(--backend="$c")
  printf 'FROM %s\nRUN echo built > /built.txt\n' "$DIND_RUN_IMAGE" >"$CW/ctx/Dockerfile"

  s=$(now_ms)
  "$GVX" run "${B[@]}" "${EXTRA[@]}" \
    -p "unix:$SOCK:unix:/var/run/docker.sock" \
    --mount "type=volume,src=$CW/docker.ext4,dst=/var/lib/docker" \
    "$DIND_IMAGE" dockerd </dev/null >"$CW/dockerd.log" 2>&1 &
  DPID=$!

  up=no
  for _ in $(seq $((BOOT_TIMEOUT * 2))); do
    kill -0 "$DPID" 2>/dev/null || break
    DOCKER_HOST="unix://$SOCK" docker info >/dev/null 2>&1 </dev/null && { up=yes; break; }
    sleep 0.5
  done
  printf 'R\t%s\tboot\t%s\t%s\t%s\n' "$c" "$([ $up = yes ] && echo 0 || echo 1)" "$(($(now_ms) - s))" \
    "$(grep -m1 -o 'platform=[a-z]*' "$CW/dockerd.log")"

  if [ "$up" = yes ]; then
    export DOCKER_HOST="unix://$SOCK"
    # Fresh client config: the user's ~/.docker may not be writable by buildx.
    export DOCKER_CONFIG="$CW/docker-config"; mkdir -p "$DOCKER_CONFIG"
    r "$c" info docker info --format '{{.Driver}} {{.CgroupVersion}} {{.OperatingSystem}}'
    r "$c" pull docker pull -q "$DIND_RUN_IMAGE"
    r "$c" run docker run --rm "$DIND_RUN_IMAGE" sh -c 'id; uname -r'
    r "$c" run_net docker run --rm "$DIND_RUN_IMAGE" sh -c 'getent hosts example.com || echo no-dns'
    r "$c" build docker build -q -t p7-build "$CW/ctx"
    r "$c" run_built docker run --rm p7-build cat /built.txt
    unset DOCKER_HOST DOCKER_CONFIG
  else
    echo "dockerd log tail ($c):"; tail -20 "$CW/dockerd.log" | sed 's/^/  /'
  fi

  kill "$DPID" 2>/dev/null; wait "$DPID" 2>/dev/null; DPID=
done
