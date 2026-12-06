#!/usr/bin/env bash
# Phase 3 + 4: startup time and resource usage. Host vs rootless Docker vs gvx.
#
# Read only on NFS. Containers use --network none / -net=none so startup
# numbers exclude network setup (one extra test includes default networking).
# Does not restart the Docker daemon unless DOCKER_RESTART=1.
#
# Usage:
#   ./phase3-startup-resources.sh 2>&1 | tee phase3.txt
#
# Optional env: N (default 30), IMAGE, DOCKER_RESTART=1

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need RUNGVX IMAGE MOUNT_ROOTS
N=${N:-30}
U=$(id -u)
UCG=/sys/fs/cgroup/user.slice/user-$U.slice/user@$U.service
read -r -a TOPS <<<"$MOUNT_ROOTS"

sec() { printf '\n=== %s ===\n' "$1"; }
now_ms() { echo $(( $(date +%s%N) / 1000000 )); }
ms() { local s e; s=$(now_ms); "$@" </dev/null >/dev/null 2>&1; local rc=$?; e=$(now_ms); echo "$((e - s)) $rc"; }
stats() { sort -n | awk -v name="$1" '{a[NR]=$1; s+=$1} END{ if(NR==0){print name" no data"; exit}
  i50=int((NR+1)*0.50); i95=int(NR*0.95+0.999); if(i95>NR)i95=NR; if(i50<1)i50=1;
  printf "S\t%s\tn=%d\tmin=%d\tp50=%d\tp95=%d\tmax=%d\tmean=%.0f\n", name, NR, a[1], a[i50], a[i95], a[NR], s/NR }'; }
pss_sum() { local s=0 p v; for p in "$@"; do v=$(awk '/^Pss:/{print $2}' "/proc/$p/smaps_rollup" 2>/dev/null); s=$((s + ${v:-0})); done; echo "$s"; }
daemon_pids() { pgrep -u "$U" -x 'dockerd|containerd|rootlesskit|slirp4netns' | tr '\n' ' '; }

RSLAVE=(); for t in "${TOPS[@]}"; do RSLAVE+=(--mount "type=bind,src=$t,dst=$t,readonly,bind-propagation=rslave"); done
GVXRO=(); for t in "${TOPS[@]}"; do GVXRO+=(-v "$t:$t:ro"); done
D=(docker run --rm --pull=never --network none)
G=("$RUNGVX" run -net=none)

repeat() {
  local name=$1; shift
  local i out fails=0 tf
  tf=$(mktemp)
  for ((i = 0; i < N; i++)); do
    out=$(ms "$@"); [ "${out#* }" = 0 ] || fails=$((fails + 1)); echo "${out% *}" >>"$tf"
  done
  stats "$name" <"$tf"; rm -f "$tf"
  [ "$fails" = 0 ] || echo "  WARN $name failures=$fails/$N"
}

sec "info"
echo "N=$N image=$IMAGE"
"$RUNGVX" version </dev/null | head -1
docker version --format 'docker server={{.Server.Version}}'
uptime

sec "startup: warm, no mounts"
"${D[@]}" "$IMAGE" true </dev/null >/dev/null 2>&1
"${G[@]}" "$IMAGE" true </dev/null >/dev/null 2>&1
repeat host_true true
repeat docker_true "${D[@]}" "$IMAGE" true
repeat gvx_true "${G[@]}" "$IMAGE" true

sec "startup: warm, with $MOUNT_ROOTS mounted ro"
repeat docker_true_mounts "${D[@]}" "${RSLAVE[@]}" "$IMAGE" true
repeat gvx_true_mounts "${G[@]}" "${GVXRO[@]}" "$IMAGE" true

sec "startup: default networking (N/3)"
N0=$N; N=$(( N / 3 > 3 ? N / 3 : 3 ))
repeat docker_true_net docker run --rm --pull=never "$IMAGE" true
repeat gvx_true_net "$RUNGVX" run "$IMAGE" true
N=$N0

if [ "${DOCKER_RESTART:-0}" = 1 ]; then
  sec "startup: docker daemon cold start"
  s=$(now_ms); systemctl --user restart docker
  until docker info >/dev/null 2>&1; do sleep 0.1; done
  echo "S	docker_daemon_restart_to_ready	$(( $(now_ms) - s ))ms"
  echo "first run after restart: $(ms "${D[@]}" "$IMAGE" true)"
fi

sec "resources: idle overhead"
DP=$(daemon_pids)
echo "R	docker_daemons_idle_pss_kB	$(pss_sum $DP)	pids: $DP"

cid=$(docker run -d --pull=never --network none "$IMAGE" sleep 60 </dev/null 2>/dev/null)
sleep 3
scope=$(find "$UCG" -maxdepth 4 -type d -name "*${cid}*" 2>/dev/null | head -1)
cpids=$(cat "$scope"/cgroup.procs 2>/dev/null | tr '\n' ' ')
shim=$(pgrep -u "$U" -f "containerd-shim.*${cid:0:12}" | tr '\n' ' ')
echo "R	docker_container_idle_pss_kB	$(pss_sum $cpids $shim)	container+shim pids: $cpids $shim"
echo "R	docker_daemons_with_container_pss_kB	$(pss_sum $(daemon_pids))"
echo "R	docker_container_memory_current_kB	$(( $(cat "$scope/memory.current" 2>/dev/null || echo 0) / 1024 ))"
docker rm -f "$cid" >/dev/null 2>&1

setsid "${G[@]}" "$IMAGE" sleep 60 </dev/null >/dev/null 2>&1 &
gpid=$!
sleep 3
gpids=$(ps -o pid= -s "$gpid" | tr '\n' ' ')
echo "R	gvx_idle_pss_kB	$(pss_sum $gpids)	pids: $gpids"
echo "R	gvx_idle_procs	$(echo $gpids | wc -w)"
kill -- -"$gpid" 2>/dev/null; wait "$gpid" 2>/dev/null

sec "resources: CPU and syscall workloads (wall ms, 5 runs each)"
W_CPU='i=0; while [ $i -lt 2000000 ]; do i=$((i+1)); done'
W_FORK='for i in $(seq 2000); do /bin/true; done'
W_SYS='dd if=/dev/zero of=/dev/null bs=1 count=500000 2>/dev/null'
W_FS='for i in $(seq 3000); do stat /usr/bin >/dev/null; done'
N0=$N; N=5
for w in CPU FORK SYS FS; do
  v=W_$w
  repeat "host_$w" sh -c "${!v}"
  repeat "docker_$w" "${D[@]}" "$IMAGE" sh -c "${!v}"
  repeat "gvx_$w" "${G[@]}" "$IMAGE" sh -c "${!v}"
done
N=$N0

sec "resources: 1 GiB allocation peak memory"
ALLOC='python3 -c "b=bytearray(b\"x\")*(1<<30); import time; time.sleep(2)"'
"${G[@]}" "$IMAGE" sh -c 'command -v python3' </dev/null >/dev/null 2>&1 || echo "WARN: no python3 in image"

cid=$(docker run -d --pull=never --network none "$IMAGE" sh -c "$ALLOC" </dev/null 2>/dev/null)
scope=$(find "$UCG" -maxdepth 4 -type d -name "*${cid}*" 2>/dev/null | head -1)
peak=0
while docker inspect -f '{{.State.Running}}' "$cid" 2>/dev/null | grep -q true; do
  p=$(cat "$scope/memory.peak" 2>/dev/null || echo 0); [ "$p" -gt "$peak" ] && peak=$p; sleep 0.2
done
echo "R	docker_alloc1g_memory_peak_MiB	$(( peak / 1048576 ))	exit=$(docker inspect -f '{{.State.ExitCode}}' "$cid")	(container cgroup only)"
docker rm -f "$cid" >/dev/null 2>&1

unit=gvxp3-$$
systemd-run --user --scope --unit="$unit" -p MemoryAccounting=yes "${G[@]}" "$IMAGE" sh -c "$ALLOC" </dev/null >/dev/null 2>&1 &
spid=$!
peak=0; maxpss=0
sleep 0.3
gscope="$UCG/app.slice/$unit.scope"
while kill -0 "$spid" 2>/dev/null; do
  p=$(cat "$gscope/memory.peak" 2>/dev/null || echo 0); [ "$p" -gt "$peak" ] && peak=$p
  ps_=$(pss_sum $(cat "$gscope/cgroup.procs" 2>/dev/null)); [ "$ps_" -gt "$maxpss" ] && maxpss=$ps_
  sleep 0.2
done
wait "$spid"; rc=$?
echo "R	gvx_alloc1g_memory_peak_MiB	$(( peak / 1048576 ))	exit=$rc	max_pss_MiB=$(( maxpss / 1024 ))	(scope: rungvx + stubs)"

sec "limits: --memory 512m with 1 GiB allocation (expect kill)"
echo "R	docker_mem_limit	$(ms "${D[@]}" --memory 512m "$IMAGE" sh -c "$ALLOC")	(ms rc)"
echo "R	gvx_mem_limit	$(ms "${G[@]}" --memory 512m "$IMAGE" sh -c "$ALLOC")	(ms rc)"

sec "limits: --cpus 2 with 4 busy loops (wall ms, unlimited vs limited)"
PAR='for j in 1 2 3 4; do (i=0; while [ $i -lt 800000 ]; do i=$((i+1)); done) & done; wait'
echo "R	docker_cpu_unlimited	$(ms "${D[@]}" "$IMAGE" sh -c "$PAR")"
echo "R	docker_cpu_2	$(ms "${D[@]}" --cpus 2 "$IMAGE" sh -c "$PAR")"
echo "R	gvx_cpu_unlimited	$(ms "${G[@]}" "$IMAGE" sh -c "$PAR")"
echo "R	gvx_cpu_2	$(ms "${G[@]}" --cpus 2 "$IMAGE" sh -c "$PAR")"

sec "summary"
echo "(S lines are wall-clock ms; R lines are single measurements)"
