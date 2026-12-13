#!/usr/bin/env bash
# Phase 13: a project's real docker compose stack inside one gvx sandbox
# (dockerd, docker CLI and compose all in the dind image), no Docker on the host.
#
# Steps, all inside the sandbox:
#   1. start dockerd (with DIND_MIRROR), time it
#   2. compose pull, time it
#   3. bring up each service in STACK_FIRST alone with --wait (the riskiest
#      first, e.g. a JVM search engine), time each
#   4. bring up the whole stack with --wait, time it
#   5. report ps (state, health), memory per container, published ports, and
#      fetch each published port from inside the sandbox
#   6. logs tail of any service that is not running or not healthy
#   7. compose down
#
# Needs (site.env or command line):
#   SAFE_TMP, NO_WRITE_PREFIX
#   DIND_IMAGE      image with dockerd, the docker CLI and compose
#   STACK_COMPOSE   the project's compose file (read only; its directory is
#                   mounted read only as the compose project directory)
# Optional:
#   DIND_MIRROR     registry mirror for dockerd (https://...)
#   STACK_ENV_FILE  --env-file for compose
#   STACK_PROFILES  compose profiles to enable (space separated)
#   STACK_FIRST     services to start alone first (space separated)
#   STACK_MEMORY    rungvx --memory for the whole sandbox (default 12g)
#   STACK_DISK      size= of the docker data volume (default: rungvx default)
#   STACK_TIMEOUT   seconds for each compose up --wait (default 600)
#   STACK_HEALTH_INTERVAL  start_interval for every service that has a
#                   healthcheck, with start_period 300s, through an override
#                   file (default 1s; Docker's default interval is 30 s); set
#                   to "none" to use the project's own. ready_* rows time
#                   each HTTP port answering 200, independent of healthchecks
#   STACK_WORK_DIR  where the work directory (docker data volume) goes; use a
#                   local disk, since dockerd's writes go there (default SAFE_TMP)
#   GVX_CACHE_DIR   rungvx layer cache; default: rungvx's own when
#                   XDG_CACHE_HOME is outside $HOME, else under SAFE_TMP
#
# Writes only in a fresh directory under the realpath of SAFE_TMP (the docker
# data volume, logs) and in the layer cache. The work directory is removed at
# exit.
#
# Output rows:
#   S step rc s detail       one per step (seconds; total in ms from the host)
#   P service state health mem          from ps and stats
#   U service port http_code            fetch of each published port
#   X service state          exit code, OOM kill, restarts, times, error
# plus the last health checks and "log <service>:" (60 lines) for any
# service that is not running or not healthy.

set -u

EVAL_SKIP_RUNGVX_CHECK=1
. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need SAFE_TMP NO_WRITE_PREFIX DIND_IMAGE STACK_COMPOSE
GVX="$EVAL_DIR/bin/rungvx"
[ -x "$GVX" ] || { echo "FATAL: $GVX missing (run eval/build.sh)"; exit 1; }
[ -f "$STACK_COMPOSE" ] || { echo "FATAL: STACK_COMPOSE $STACK_COMPOSE not found"; exit 1; }
if [ -n "${STACK_ENV_FILE:-}" ] && [ ! -f "$STACK_ENV_FILE" ]; then
  echo "FATAL: STACK_ENV_FILE $STACK_ENV_FILE not found"; exit 1
fi

STACK_MEMORY=${STACK_MEMORY:-12g}
STACK_TIMEOUT=${STACK_TIMEOUT:-600}

SAFE_REAL=$(realpath -e "$SAFE_TMP") || { echo "FATAL: $SAFE_TMP missing"; exit 1; }
case "$SAFE_REAL" in "$NO_WRITE_PREFIX"|"$NO_WRITE_PREFIX"/*) echo "FATAL: SAFE_TMP resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
BASE=$SAFE_REAL
if [ -n "${STACK_WORK_DIR:-}" ]; then
  BASE=$(realpath -e "$STACK_WORK_DIR") || { echo "FATAL: STACK_WORK_DIR $STACK_WORK_DIR missing"; exit 1; }
  case "$BASE" in "$NO_WRITE_PREFIX"|"$NO_WRITE_PREFIX"/*) echo "FATAL: STACK_WORK_DIR resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
fi
WD=$(mktemp -d "$BASE/p13-$(id -un)-$(hostname -s)-XXXX") || exit 1
mkdir "$WD/out"

# Layer cache: never the network home.
CACHE=()
if [ -n "${GVX_CACHE_DIR:-}" ]; then
  CACHE=(-cache-dir "$GVX_CACHE_DIR")
elif [ -z "${XDG_CACHE_HOME:-}" ] || [ "${XDG_CACHE_HOME#"$HOME"/}" != "$XDG_CACHE_HOME" ]; then
  CACHE=(-cache-dir "$SAFE_REAL/gvx-demo-cache-$(id -un)")
fi

VOL="type=volume,src=$WD/docker.ext4,dst=/var/lib/docker"
[ -n "${STACK_DISK:-}" ] && VOL+=",size=$STACK_DISK"
CDIR=$(cd "$(dirname "$STACK_COMPOSE")" && pwd)
CFILE=$(basename "$STACK_COMPOSE")
ENVARGS=()
if [ -n "${STACK_ENV_FILE:-}" ]; then
  ENVARGS=(-v "$(realpath -e "$STACK_ENV_FILE"):/stack.env:ro" -e "ENVFILE=/stack.env")
fi

cleanup() { rm -rf -- "$WD"; }
trap cleanup EXIT

echo "work=$WD ($(df -PT "$WD" | awk 'NR==2 {print $2}'))"
echo "health_interval=${STACK_HEALTH_INTERVAL:-1s} dind_image=$DIND_IMAGE compose=$STACK_COMPOSE memory=$STACK_MEMORY disk=${STACK_DISK:-default} first=${STACK_FIRST:-none} profiles=${STACK_PROFILES:-none} cache=${CACHE[1]:-rungvx default}"
"$GVX" version </dev/null | head -1
echo "host: $(nproc) cpus, $(awk '/MemAvailable/ {printf "%.1f GiB available", $2/1048576}' /proc/meminfo)"

# The script runs inside the sandbox. dockerd logs to the data volume: the
# dind entrypoint mounts a tmpfs over /tmp.
INNER='
now() { date +%s; }
start() { echo "starting $1 at $(date +%T)"; }
step() { printf "S\t%s\t%s\t%s\t%s\n" "$1" "$2" "$3" "$4"; }
export DOCKER_HOST=unix:///var/run/docker.sock
C="docker compose -p p13 -f /stack/$CFILE"
[ -n "${ENVFILE:-}" ] && C="$C --env-file $ENVFILE"
for p in $PROFILES; do C="$C --profile $p"; done

start dockerd; s=$(now)
(dockerd-entrypoint.sh dockerd $MIRROR >/var/lib/docker/dockerd.log 2>&1 &)
i=0; until docker info >/dev/null 2>&1; do
  i=$((i+1)); if [ $i -gt 240 ]; then step dockerd 1 $(($(now)-s)) "no answer"; tail -20 /var/lib/docker/dockerd.log; exit 1; fi; sleep 0.5
done
step dockerd 0 $(($(now)-s)) "$(docker info --format "{{.Driver}} {{.ServerVersion}} cgroup{{.CgroupVersion}}")"

cd /stack
if [ "$HINT" != none ]; then
  # Services with a healthcheck, from the normalized config: "  name:" at
  # two spaces under services, "    healthcheck:" at four.
  hs=$($C config 2>/dev/null | awk "/^services:/ {f=1; next} /^[^ ]/ {f=0} f && /^  [^ ]/ {svc=\$1; sub(/:\$/, \"\", svc)} f && /^    healthcheck:/ {print svc}")
  O=/var/lib/docker/p13-override.yml
  # start_period: failures while starting do not count; start_interval:
  # how often to check meanwhile. The steady interval is unchanged.
  { echo "services:"; for h in $hs; do printf "  %s:\n    healthcheck:\n      start_period: 300s\n      start_interval: %s\n" "$h" "$HINT"; done; } >$O
  C="$C -f $O"
  echo "healthcheck start_interval $HINT, start_period 300s for: $(echo $hs)"
fi
start pull; s=$(now); o=$($C pull -q 2>&1); rc=$?
step pull $rc $(($(now)-s)) "$(echo "$o" | tail -3 | tr "\n" " " | cut -c1-200)"
docker image ls --format "{{.Repository}}:{{.Tag}} {{.Size}}" | sed "s/^/image /"

for svc in $FIRST; do
  start "up_$svc"; s=$(now); o=$(timeout $TMO $C up -d --wait "$svc" 2>&1); rc=$?
  step "up_$svc" $rc $(($(now)-s)) "$(echo "$o" | tail -2 | tr "\n" " " | cut -c1-200)"
done
start up_all; s=$(now); o=$(timeout $TMO $C up -d --wait 2>&1); rc=$?
step up_all $rc $(($(now)-s)) "$(echo "$o" | tail -3 | tr "\n" " " | cut -c1-200)"
# Our own readiness, independent of the project healthchecks: poll every
# published port that answers HTTP until it returns 200, timed from the start
# of up_all. Ports that never speak HTTP (debug, database) are skipped after
# the first try.
# Collect "service container_port host_port" first: jobs started inside a
# pipeline would belong to its subshell, and wait below would not see them.
pl=$(for id in $($C ps -q); do
  n=$(docker inspect -f "{{.Name}}" "$id" | sed "s#^/p13-##; s#-1\$##")
  docker port "$id" 2>/dev/null | grep -v "\[::\]" | while read -r cp _ hp; do echo "$n $cp ${hp##*:}"; done
done)
while read -r n cp port; do
    [ -n "$n" ] || continue
    case "$cp" in 5005/*|5432/*|11211/*) continue ;; esac
    ( t0=$(now); seen=
    while :; do
      code=$(wget -q -S -O /dev/null -T 2 "http://127.0.0.1:$port/actuator/health" 2>&1 | awk "/^ *HTTP\// {c=\$2} END {print c+0}")
      [ "$code" = 200 ] || code=$(wget -q -S -O /dev/null -T 2 "http://127.0.0.1:$port/" 2>&1 | awk "/^ *HTTP\// {c=\$2} END {print c+0}")
      if [ "$code" = 200 ]; then step "ready_$n:${cp%/*}" 0 $(($(now)-s)) "HTTP 200"; break; fi
      [ "$code" != 0 ] && seen=1
      # A port that never answered HTTP at all after 60 s does not speak it.
      if [ -z "${seen:-}" ] && [ $(($(now)-t0)) -gt 60 ]; then step "ready_$n:${cp%/*}" 0 $(($(now)-s)) "no HTTP answer in 60 s, skipped"; break; fi
      if [ $(($(now)-t0)) -gt "$TMO" ]; then step "ready_$n:${cp%/*}" 1 $(($(now)-s)) "last HTTP $code"; break; fi
      sleep 0.5
    done ) &
done <<EOP
$pl
EOP
# Each port is polled in its own background loop, so one slow or silent port
# does not delay the timing of the others.
wait

docker stats --no-stream --format "{{.Name}} {{.MemUsage}}" >/tmp/stats 2>/dev/null
for id in $($C ps -a -q); do
  n=$(docker inspect -f "{{.Name}}" "$id" | sed "s#^/p13-##; s#-1\$##")
  st=$(docker inspect -f "{{.State.Status}}" "$id")
  h=$(docker inspect -f "{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}" "$id")
  m=$(grep "^p13-$n-1 " /tmp/stats | cut -d" " -f2- | cut -d/ -f1)
  printf "P\t%s\t%s\t%s\t%s\n" "$n" "$st" "$h" "${m:--}"
  docker port "$id" 2>/dev/null | grep -v "\[::\]" | while read -r cp _ hp; do
    port=${hp##*:}
    code=$(wget -q -S -O /dev/null -T 5 "http://127.0.0.1:$port/" 2>&1 | awk "/^ *HTTP\\// {c=\$2} END {print c+0}")
    printf "U\t%s\t%s\t%s\n" "$n" "$cp->$port" "$code"
  done
  if [ "$st" != running ] || { [ "$h" != healthy ] && [ "$h" != none ]; }; then
    printf "X\t%s\t%s\n" "$n" "$(docker inspect -f "exit={{.State.ExitCode}} oom={{.State.OOMKilled}} restarts={{.RestartCount}} started={{.State.StartedAt}} finished={{.State.FinishedAt}} error={{.State.Error}}" "$id")"
    docker inspect -f "{{if .State.Health}}{{range .State.Health.Log}}{{.ExitCode}} {{.Output}}|{{end}}{{end}}" "$id" | tr "|" "\n" | tail -3 | cut -c1-220 | sed "s/^/  health: /"
    echo "log $n:"; docker logs --tail 60 "$id" 2>&1 | cut -c1-220 | sed "s/^/  /"
  fi
done

start down; s=$(now); $C down -t 5 >/dev/null 2>&1; step down $? $(($(now)-s)) ""
'

MIRROR=
[ -n "${DIND_MIRROR:-}" ] && MIRROR="--registry-mirror=$DIND_MIRROR"
s=$(date +%s%3N)
"$GVX" run "${CACHE[@]}" --memory "$STACK_MEMORY" --auto-publish \
  -v "$CDIR:/stack:ro" "${ENVARGS[@]}" \
  --mount "$VOL" \
  -e "USER=$(id -un)" -e "CFILE=$CFILE" -e "MIRROR=$MIRROR" -e "FIRST=${STACK_FIRST:-}" -e "PROFILES=${STACK_PROFILES:-}" -e "TMO=$STACK_TIMEOUT" -e "HINT=${STACK_HEALTH_INTERVAL:-1s}" \
  "$DIND_IMAGE" sh -c "$INNER" </dev/null 2>&1 | grep --line-buffered -v 'platform=\|auto-publish enabled'
printf 'S\ttotal\t%s\t%s\t\n' "${PIPESTATUS[0]}" "$(($(date +%s%3N) - s))"
