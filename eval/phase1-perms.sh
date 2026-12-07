#!/usr/bin/env bash
# Phase 1: users, groups and write permissions. Host vs rootless Docker vs gvx.
#
# Writes only inside $GROUP_DIR/p1-<host>-<pid> (plus gvx's .gvx_meta files at
# the $GROUP_DIR mount root), all removed at the end. The read-only probe dir
# is mounted :ro in both runtimes and only read on the host.
#
# Usage:
#   ./phase1-perms.sh 2>&1 | tee phase1.txt
#
# Settings come from eval/site.env. RO_FILE (optional): a file under
# $RO_SCAN_ROOT readable only through a supplementary group; auto-detected.

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need RUNGVX IMAGE SAFE_TMP GROUP_NAME GROUP_DIR RO_SCAN_ROOT NO_WRITE_PREFIX
ME=$(id -u)
MYGID=$(id -g)
GROUP_GID=$(getent group "$GROUP_NAME" | cut -d: -f3)

SAFE_REAL=$(realpath -e "$SAFE_TMP") || { echo "FATAL: $SAFE_TMP missing"; exit 1; }
case "$SAFE_REAL" in "$NO_WRITE_PREFIX"/*) echo "FATAL: SAFE_TMP resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
GROUP_REAL=$(realpath -e "$GROUP_DIR") || { echo "FATAL: $GROUP_DIR missing"; exit 1; }

assert_safe() {
  local p
  p=$(realpath -m "$1")
  case "$p" in "$SAFE_REAL"/*) return 0 ;; esac
  echo "FATAL: refusing to write outside $SAFE_REAL: $1 -> $p"
  exit 1
}

sec() { printf '\n=== %s ===\n' "$1"; }

sec "setup"
vd="${GVX_VOLUME_DIR:-${XDG_DATA_HOME:-$HOME/.local/share}/gvx/volumes}"
case "$(findmnt -T "$(dirname "$HOME")" -n -o FSTYPE)" in
  nfs*|autofs) case "$vd" in "$HOME"/*) echo "WARN: gvx volume dir is on home NFS ($vd). Not used here; set GVX_VOLUME_DIR for later phases." ;; esac ;;
esac

if [ -z "${RO_FILE:-}" ]; then
  echo "searching $RO_SCAN_ROOT for a group-only readable file (read only, max 60s)..."
  RO_FILE=$(timeout 60 find "$RO_SCAN_ROOT" -maxdepth 4 -type f ! -user "$ME" ! -perm -o=r -readable -print -quit 2>/dev/null)
fi
[ -n "$RO_FILE" ] || { echo "FATAL: no RO_FILE found; set RO_FILE=..."; exit 1; }
RO_REAL=$(realpath -e "$RO_FILE")
RO_DIR=$(dirname "$RO_REAL")
RO_NAME=$(basename "$RO_REAL")
printf 'RO_FILE=%s\nRO_REAL=%s\n' "$RO_FILE" "$RO_REAL"
stat -c 'ro_file %u:%g %a %n' "$RO_REAL"
stat -c 'ro_dir  %u:%g %a %n' "$RO_DIR"
stat -c 'group_dir %u:%g %a %n' "$GROUP_REAL"
echo "host umask=$(umask) group_gid=$GROUP_GID"

SUB="p1-$(hostname -s)-$$"
D="$GROUP_REAL/$SUB"
assert_safe "$D"
mkdir "$D" || exit 1
echo secret >"$D/own_600"; chmod 600 "$D/own_600"
echo shared >"$D/own_640"; chmod 640 "$D/own_640"
stat -c 'fixture %u:%g %a %n' "$D" "$D/own_600" "$D/own_640"

INNER=$(cat <<'EOF'
D="$G/$SUB"
r() { n=$1; shift; o=$("$@" 2>&1); c=$?; printf 'R\t%s\t%s\t%s\t%s\n' "$TAG" "$n" "$c" "$(printf '%s' "$o" | head -1 | cut -c1-120)"; }
r id id
r umask sh -c umask
r stat_groupdir stat -c '%u:%g %a' "$G"
r list_groupdir ls "$G"
r stat_own600 stat -c '%u:%g %a' "$D/own_600"
r read_own600 cat "$D/own_600"
r read_own640 cat "$D/own_640"
r testw_own600 test -w "$D/own_600"
r write_own600 sh -c "echo more >> '$D/own_600'"
r create sh -c "echo hi > '$D/$TAG.f'"
r stat_new stat -c '%u:%g %a' "$D/$TAG.f"
r mkdir mkdir "$D/$TAG.d"
r create_in_dir sh -c "echo hi > '$D/$TAG.d/f'"
r chmod_640 chmod 640 "$D/$TAG.f"
r chgrp_group chgrp "$WG" "$D/$TAG.f"
r chown_other chown 1234 "$D/$TAG.f"
r stat_after stat -c '%u:%g %a' "$D/$TAG.f"
r rename mv "$D/$TAG.f" "$D/$TAG.f2"
r symlink ln -s "$TAG.f2" "$D/$TAG.l"
r readlink readlink "$D/$TAG.l"
r create_delete sh -c "echo x > '$D/$TAG.x' && rm '$D/$TAG.x'"
r ro_stat stat -c '%u:%g %a' "$R/$RN"
r ro_read head -c 16 "$R/$RN"
r ro_list sh -c "ls '$R' | wc -l"
EOF
)

results=()
case_run() {
  local tag=$1; shift
  printf -- '--- %s ---\n' "$tag"
  local out
  out=$(timeout 180 "$@" </dev/null 2>&1)
  local rc=$?
  printf '%s\n' "$out" | grep -v '^R	' | sed 's/^/  /' | head -15
  printf '%s\n' "$out" | grep '^R	'
  echo "  [runtime rc=$rc]"
  results+=("$out")
}

envs=(-e "SUB=$SUB" -e "WG=$GROUP_GID" -e "RN=$RO_NAME")

sec "host"
case_run host env TAG=host G="$GROUP_REAL" R="$RO_DIR" SUB="$SUB" WG="$GROUP_GID" RN="$RO_NAME" sh -c "$INNER"

sec "docker"
for u in 0:0 "$ME:$MYGID" 1000:1000; do
  t="docker-${u%%:*}"
  case_run "$t" docker run --rm --pull=never -u "$u" -e TAG="$t" -e G=/g -e R=/r "${envs[@]}" \
    -v "$GROUP_REAL:/g" -v "$RO_DIR:/r:ro" "$IMAGE" sh -c "$INNER"
done

sec "gvx"
for u in 0:0 "$ME:$MYGID" 1000:1000; do
  t="gvx-${u%%:*}"
  case_run "$t" "$RUNGVX" run -u "$u" -e TAG="$t" -e G=/g -e R=/r "${envs[@]}" \
    -v "$GROUP_REAL:/g" -v "$RO_DIR:/r:ro" "$IMAGE" sh -c "$INNER"
done

sec "host view of everything created"
( shopt -s dotglob nullglob; cd "$D" && for f in *; do
    stat -c 'H	%n	%u:%g	%a	%F' "$f"
    [ -d "$f" ] && [ ! -L "$f" ] && for g in "$f"/*; do [ -e "$g" ] && stat -c 'H	%n	%u:%g	%a	%F' "$g"; done
  done )
ls -lnA "$GROUP_REAL" | grep -E 'gvx_meta|p1-' | sed 's/^/  /'

sec "summary (TAG op rc)"
printf '%s\n' "${results[@]}" | awk -F'\t' '$1=="R"{k=$3; v[$2,k]=$4; tags[$2]=1; ops[k]=1; if(!(k in ord)){ord[k]=++n; name[n]=k}}
  END{ printf "%-16s","op"; for(t in tags) hdr=hdr" "t; split("host docker-0 docker-'"$ME"' docker-1000 gvx-0 gvx-'"$ME"' gvx-1000",T," ");
       for(i=1;i<=7;i++) printf "%-12s", T[i]; print "";
       for(j=1;j<=n;j++){ printf "%-16s", name[j]; for(i=1;i<=7;i++){ x=v[T[i],name[j]]; printf "%-12s", (x==""?"-":x)} print "" } }'

sec "cleanup"
assert_safe "$D"
rm -rf -- "$D"
for m in "$GROUP_REAL/.gvx_meta" "$GROUP_REAL/.gvx_meta.lock"; do
  [ -e "$m" ] && assert_safe "$m" && rm -f -- "$m"
done
echo "cleanup=$( [ -e "$D" ] && echo failed || echo ok)"
