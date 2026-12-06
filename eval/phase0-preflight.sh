#!/usr/bin/env bash
# Phase 0 preflight: rootless Docker vs gvx on a Linux workstation.
# Only writes under $SAFE_TMP, plus the image caches of Docker and rungvx
# wherever your current env points them. Never writes under $NO_WRITE_PREFIX. Does not set or change any env var; it reports them. If either
# image cache resolves to home NFS, pulls and runs are skipped
# (override with ALLOW_HOME_CACHE=1).
#
# Usage:
#   ./phase0-preflight.sh 2>&1 | tee phase0.txt
#
# Settings come from eval/site.env (see site.env.example).

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need RUNGVX IMAGE SAFE_TMP GROUP_NAME GROUP_DIR MOUNT_ROOTS NO_WRITE_PREFIX
T=20

SAFE_REAL=$(realpath -e "$SAFE_TMP" 2>/dev/null) || { echo "FATAL: SAFE_TMP $SAFE_TMP not found"; exit 1; }
case "$SAFE_REAL" in
  "$NO_WRITE_PREFIX"/*) echo "FATAL: SAFE_TMP resolves inside $NO_WRITE_PREFIX ($SAFE_REAL)"; exit 1 ;;
esac

sec() { printf '\n=== %s ===\n' "$1"; }
kv()  { printf '%s=%s\n' "$1" "$2"; }
run() { printf '$ %s\n' "$*"; timeout "$T" bash -c "$*" </dev/null 2>&1 | sed 's/^/  /'; printf '  [rc=%s]\n' "${PIPESTATUS[0]}"; }

assert_safe() {
  local p
  p=$(realpath -m "$1")
  case "$p" in
    "$SAFE_REAL"|"$SAFE_REAL"/*) return 0 ;;
  esac
  echo "FATAL: refusing to write outside $SAFE_REAL: $1 -> $p"
  exit 1
}

tsec() {
  local s e
  s=$(date +%s.%N)
  timeout 900 bash -c "$*" </dev/null >/tmp/gvx-p0-last.log 2>&1
  local rc=$?
  e=$(date +%s.%N)
  awk -v s="$s" -v e="$e" -v rc="$rc" 'BEGIN{printf "%.3f rc=%s\n", e-s, rc}'
}

sec "host"
kv date "$(date -Is)"
kv hostname "$(hostname -f 2>/dev/null || hostname)"
kv kernel "$(uname -r)"
kv distro "$(. /etc/os-release && echo "$PRETTY_NAME")"
kv cpus "$(nproc)"
kv cpu_model "$(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | xargs)"
kv mem_total "$(grep MemTotal /proc/meminfo | awk '{print $2" kB"}')"

sec "environment (read only, nothing is changed)"
exist_ancestor() {
  local p
  p=$(realpath -m "$1")
  while [ ! -e "$p" ] && [ "$p" != / ]; do p=$(dirname "$p"); done
  echo "$p"
}
where() {
  local p m
  p=$(exist_ancestor "$1")
  m=$(findmnt -T "$p" -n -o TARGET,FSTYPE 2>/dev/null | head -1)
  printf '%s  [mount: %s, free: %s]\n' "$p" "${m:-?}" "$(df -h --output=avail "$p" 2>/dev/null | tail -1 | xargs)"
}
for v in HOME TMPDIR XDG_CACHE_HOME XDG_DATA_HOME XDG_RUNTIME_DIR GVX_VOLUME_DIR GVX_KEEP_BLOBS \
         DOCKER_HOST DOCKER_CONFIG GOPATH GOMODCACHE GOCACHE GOSUMDB GOPROXY GOTOOLCHAIN \
         HTTP_PROXY HTTPS_PROXY NO_PROXY SSL_CERT_FILE SSL_CERT_DIR KRB5CCNAME; do
  kv "$v" "${!v-<unset>}"
done
GVX_CACHE_EFF="${XDG_CACHE_HOME:-$HOME/.cache}/gvx"
kv gvx_cache_effective "$(where "$(dirname "$GVX_CACHE_EFF")")"
DOCKER_ROOT=$(timeout $T docker info --format '{{.DockerRootDir}}' 2>/dev/null)
kv docker_root_effective "$( [ -n "$DOCKER_ROOT" ] && where "$DOCKER_ROOT" || echo unknown)"
kv home_fs "$(where "$HOME")"

on_home_nfs() {
  local p fs
  p=$(exist_ancestor "$1")
  fs=$(findmnt -T "$p" -n -o FSTYPE 2>/dev/null | head -1)
  case "$(realpath -m "$p")/" in "$(realpath -m "$HOME")"/*) ;; *) return 1 ;; esac
  case "$fs" in nfs*|autofs) return 0 ;; esac
  return 1
}
PULL_OK=1
if [ "${ALLOW_HOME_CACHE:-0}" != 1 ]; then
  if on_home_nfs "$(dirname "$GVX_CACHE_EFF")"; then
    echo "WARN: gvx layer cache would land on home NFS. Set XDG_CACHE_HOME to local disk (or ALLOW_HOME_CACHE=1). Skipping pulls and runs."
    PULL_OK=0
  fi
  if [ -n "$DOCKER_ROOT" ] && on_home_nfs "$DOCKER_ROOT"; then
    echo "WARN: rootless Docker data root is on home NFS ($DOCKER_ROOT). Skipping pulls and runs."
    PULL_OK=0
  fi
fi
kv pull_ok "$PULL_OK"

sec "kernel security"
kv lsm "$(cat /sys/kernel/security/lsm 2>/dev/null || echo unreadable)"
kv ptrace_scope "$(cat /proc/sys/kernel/yama/ptrace_scope 2>/dev/null || echo n/a)"
kv unprivileged_userns_clone "$(cat /proc/sys/kernel/unprivileged_userns_clone 2>/dev/null || echo n/a)"
kv apparmor_restrict_unprivileged_userns "$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null || echo n/a)"
kv max_user_namespaces "$(cat /proc/sys/user/max_user_namespaces 2>/dev/null || echo n/a)"
kv seccomp_actions "$(cat /proc/sys/kernel/seccomp/actions_avail 2>/dev/null || echo n/a)"
kv cgroup_fs "$(stat -fc %T /sys/fs/cgroup)"
U=$(id -u)
kv user_cgroup_controllers "$(cat /sys/fs/cgroup/user.slice/user-$U.slice/user@$U.service/cgroup.controllers 2>/dev/null || echo n/a)"

sec "identity"
kv id "$(id)"
kv primary_gid "$(id -g)"
kv ngroups "$(id -G | wc -w)"
kv group_entry "$(getent group "$GROUP_NAME" | cut -d: -f1-3)"
WG=$(getent group "$GROUP_NAME" | cut -d: -f3)
if [ -n "$WG" ]; then
  if [ "$WG" = "$(id -g)" ]; then kv group_membership primary
  elif id -G | tr ' ' '\n' | grep -qx "$WG"; then kv group_membership supplementary
  else kv group_membership none
  fi
fi
kv subuid "$(grep "^$(id -un):" /etc/subuid 2>/dev/null || echo none)"
kv subgid "$(grep "^$(id -un):" /etc/subgid 2>/dev/null || echo none)"
run "klist 2>&1 | head -8"
kv krb5ccname "${KRB5CCNAME:-unset}"

sec "paths"
for p in "$SAFE_TMP" "$GROUP_DIR" $MOUNT_ROOTS ${EXTRA_PATHS:-}; do
  printf -- '- %s\n' "$p"
  kv "  realpath" "$(timeout $T realpath -e "$p" 2>&1)"
  kv "  ls" "$(timeout $T ls -ld "$p" 2>&1)"
done

sec "mounts"
for p in "$SAFE_REAL" $MOUNT_ROOTS ${EXTRA_PATHS:-}; do
  run "findmnt -T '$p' -o TARGET,SOURCE,FSTYPE,OPTIONS -n"
done
run "findmnt -t autofs -n -o TARGET,SOURCE | grep -E '^($(echo $MOUNT_ROOTS | tr ' ' '|'))' | head -20"
run "findmnt -t nfs,nfs4 -n | wc -l"

sec "rootless docker"
kv DOCKER_HOST "${DOCKER_HOST:-unset}"
run "docker context show"
run "docker version --format 'client={{.Client.Version}} server={{.Server.Version}}'"
run "docker info --format 'driver={{.Driver}} runtime={{.DefaultRuntime}} cgroup={{.CgroupDriver}}/v{{.CgroupVersion}} security={{.SecurityOptions}} root={{.DockerRootDir}}'"
run "systemctl --user show docker -p Environment -p ActiveState -p ExecMainStartTimestamp"
run "ps -o pid,rss,comm -u $(id -un) | grep -E 'dockerd|containerd|rootlesskit|slirp4netns|pasta|vpnkit' || true"

sec "gvx"
kv rungvx_path "$(command -v "$RUNGVX" || echo "$RUNGVX")"
run "'$RUNGVX' version"
run "'$RUNGVX' system info"

if [ "$PULL_OK" != 1 ]; then sec "done (pulls and runs skipped, see WARN above)"; exit 0; fi

sec "image pull"
echo "docker pull:"; tsec "docker pull '$IMAGE'"; tail -2 /tmp/gvx-p0-last.log
echo "rungvx pull:"; tsec "'$RUNGVX' image pull '$IMAGE'"; tail -2 /tmp/gvx-p0-last.log
run "docker image inspect '$IMAGE' --format 'size={{.Size}} id={{.Id}}'"
run "'$RUNGVX' image ls | head -5"

sec "smoke test"
echo "docker run true:"; tsec "docker run --rm '$IMAGE' true"
echo "rungvx run true:"; tsec "'$RUNGVX' run '$IMAGE' true"; tail -3 /tmp/gvx-p0-last.log
run "'$RUNGVX' run '$IMAGE' sh -c 'id; uname -a; cat /etc/os-release | head -2'"

sec "gvx .gvx_meta behaviour (writes only under SAFE_TMP)"
W="$SAFE_TMP/gvx-p0-$(hostname -s)-$$"
assert_safe "$W"
mkdir -p "$W/ro" "$W/rw" && echo hello >"$W/ro/f" && echo hello >"$W/rw/f"
run "'$RUNGVX' run -v '$W/ro:/w:ro' '$IMAGE' sh -c 'ls -ln /w; cat /w/f; touch /w/x'"
kv ro_meta_files "$(ls -A "$W/ro" | grep -c gvx || true)"
run "'$RUNGVX' run -v '$W/rw:/w' '$IMAGE' sh -c 'ls -ln /w; chmod 600 /w/f; chown 1234:5678 /w/f; ls -ln /w/f; echo new >/w/n; ls -ln /w/n'"
run "ls -lnA '$W/rw'"
run "stat -c '%n uid=%u gid=%g mode=%a' '$W/rw/f' '$W/rw/n'"
assert_safe "$W"
rm -rf -- "$W"
kv cleanup "$( [ -e "$W" ] && echo failed || echo ok)"

sec "done"
