#!/usr/bin/env bash
# Phase 1b: perms=host (passthrough writes) and --user=host.
# See eval/specs/hostfs-passthrough-writes.md section 7.4.
#
# Writes only inside $GROUP_DIR/p1b-<host>-<pid>, removed at exit. The
# read-only probe dir is mounted readonly and only read.
#
# Runs:
#   R1 perms=host, guest root
#   R2 perms=host, --user=host --umask host (host umask 022, then 002)
#   R1 and R2 also set symlinks=host; R2nosym shows perms=host without it
#   R3 default mode, guest root (control)
#   R4 perms=host,readonly on the read-only probe dir, --user=host --umask host and --user=1234
#   U* the same with the upstream build (bin/rungvx-upstream) and its own
#      options: perms=host with --umask host, as guest root (U1) and as
#      --user=<uid>:<gid> (U2, U2u002), default mode (U3), readonly probe (U4)
#
# Usage:
#   ./phase1b-passthrough.sh 2>&1 | tee results/phase1b-<tag>.txt

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need RUNGVX IMAGE SAFE_TMP GROUP_NAME GROUP_DIR RO_SCAN_ROOT NO_WRITE_PREFIX
ME=$(id -u)
MYGID=$(id -g)
NOGRP=65533
id -G | tr ' ' '\n' | grep -qx "$NOGRP" && { echo "FATAL: test gid $NOGRP is one of your groups"; exit 1; }

SAFE_REAL=$(realpath -e "$SAFE_TMP") || { echo "FATAL: $SAFE_TMP missing"; exit 1; }
case "$SAFE_REAL" in "$NO_WRITE_PREFIX"/*) echo "FATAL: SAFE_TMP resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
GROUP_REAL=$(realpath -e "$GROUP_DIR") || { echo "FATAL: $GROUP_DIR missing"; exit 1; }
D="$GROUP_REAL/p1b-$(hostname -s)-$$"
case "$(realpath -m "$D")" in "$SAFE_REAL"/*) ;; *) echo "FATAL: unsafe D=$D"; exit 1 ;; esac
mkdir "$D" || exit 1
trap 'rm -rf -- "$D"' EXIT

if [ -z "${RO_FILE:-}" ]; then
  RO_FILE=$(timeout 60 find "$RO_SCAN_ROOT" -maxdepth 4 -type f ! -user "$ME" ! -perm -o=r -readable -print -quit 2>/dev/null)
fi
[ -n "$RO_FILE" ] || { echo "FATAL: no RO_FILE found; set RO_FILE=..."; exit 1; }
RO_REAL=$(realpath -e "$RO_FILE"); RO_DIR=$(dirname "$RO_REAL"); RO_NAME=$(basename "$RO_REAL")

sec() { printf '\n=== %s ===\n' "$1"; }
sec setup
echo "D=$D me=$ME:$MYGID nogrp=$NOGRP"
stat -c 'group_dir %a %u:%g %n' "$GROUP_REAL"
stat -c 'ro_file %a %u:%g %n' "$RO_REAL"

# Guest actions in /w. One R line per case: R <tag> <case> <rc> <output>.
INNER='umask 002
r() { n=$1; shift; o=$("$@" 2>&1); c=$?; printf "R\t%s\t%s\t%s\t%s\n" "$TAG" "$n" "$c" "$(printf %s "$o" | tr "\n" " " | cut -c1-120)"; }
r id id
r E1_touch touch /w/f
r E2_mkdir mkdir /w/d
r stat_created stat -c "%a %u:%g %n" /w/f /w/d
r E3_suid install -m 4755 /bin/true /w/x
r E4_chmod chmod 600 /w/f
r E5_chgrp_own chgrp "$MYGID" /w/f
r E6_chgrp_other chgrp "$NOGRP" /w/f
r E7_chown_root chown 0 /w/f
r E8_chown_me chown "$ME" /w/f
r E9_symlinks sh -c "ln -s /projects/x /w/l && ln -s ../f /w/r && readlink /w/l /w/r"
r stat_guest stat -c "%a %u:%g %n" /w/f /w/d /w/x
if command -v git >/dev/null; then r E13_git sh -c "git init -q /w/repo && git -C /w/repo status --short"; fi
if command -v python3 >/dev/null; then r E14_venv sh -c "python3 -m venv --without-pip /w/venv && readlink /w/venv/bin/python"; fi
true'

hostcheck() { # dir
  echo "  host view:"
  ( cd "$1" && stat -c '    %a %U:%G %n' f d x 2>&1; for l in l r venv/bin/python; do [ -L "$l" ] && echo "    link $l -> $(readlink "$l")"; done
    echo "    gvx_meta files: $(find . -maxdepth 1 -name '.gvx_meta*' | wc -l)" )
}

run() { # tag umask mount-opts extra-args...
  local tag=$1 um=$2 opts=$3; shift 3
  local w="$D/$tag"; mkdir "$w"
  sec "$tag (host umask $um, mount $opts${*:+, $*})"
  ( umask "$um"; "${BIN:-$RUNGVX}" run -net=none "$@" -e TAG="$tag" -e ME="$ME" -e MYGID="$MYGID" -e NOGRP="$NOGRP" \
      --mount "type=bind,src=$w,dst=/w$opts" "$IMAGE" sh -c "$INNER" </dev/null 2>&1 | grep -v '^rungvx: platform' )
  hostcheck "$w"
}

run R1 022 ",perms=host,symlinks=host"
run R2 022 ",perms=host,symlinks=host" --user=host --umask host
run R2u002 002 ",perms=host,symlinks=host" --user=host --umask host
run R2nosym 022 ",perms=host" --user=host --umask host
run R3 022 ""

if [ -x "$RUNGVX_UP" ]; then
  BIN=$RUNGVX_UP run U1 022 ",perms=host" --umask host
  BIN=$RUNGVX_UP run U2 022 ",perms=host" --umask host --user="$ME:$MYGID"
  BIN=$RUNGVX_UP run U2u002 002 ",perms=host" --umask host --user="$ME:$MYGID"
  BIN=$RUNGVX_UP run U3 022 ""
else
  echo "note: $RUNGVX_UP missing, upstream runs skipped"
fi

ROINNER='r() { n=$1; shift; o=$("$@" 2>&1); c=$?; printf "R\t%s\t%s\t%s\t%s\n" "$TAG" "$n" "$c" "$(printf %s "$o" | tr "\n" " " | cut -c1-120)"; }
r id id
r E11_ls stat -c "%a %u:%g" "/ro/$RO_NAME"
r E11_cat sh -c "head -c 1 /ro/$RO_NAME >/dev/null && echo readable"
r E16_write touch /ro/gvx-probe'
for u in host 1234; do
  sec "R4 readonly probe, --user=$u"
  "$RUNGVX" run -net=none --user="$u" -e TAG="R4-$u" -e RO_NAME="$RO_NAME" \
    --mount "type=bind,src=$RO_DIR,dst=/ro,readonly,perms=host" "$IMAGE" sh -c "$ROINNER" </dev/null 2>&1 | grep -v '^rungvx: platform'
done
if [ -x "$RUNGVX_UP" ]; then
  sec "U4 readonly probe, upstream perms=host, --user=$ME:$MYGID"
  "$RUNGVX_UP" run -net=none --user="$ME:$MYGID" -e TAG="U4" -e RO_NAME="$RO_NAME" \
    --mount "type=bind,src=$RO_DIR,dst=/ro,readonly,perms=host" "$IMAGE" sh -c "$ROINNER" </dev/null 2>&1 | grep -v '^rungvx: platform'
fi
[ -e "$RO_DIR/gvx-probe" ] && echo "FATAL: readonly mount was written: $RO_DIR/gvx-probe"
[ -e "$RO_DIR/.gvx_meta.lock" ] && echo "note: $RO_DIR has a .gvx_meta.lock (check it predates this run)"
true
