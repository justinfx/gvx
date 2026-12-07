#!/usr/bin/env bash
# Phase 6: copy-on-write overlay over a host directory (hostfs-overlay-lower).
#
# Two lowers, each mounted with --mount type=overlay,driver=hostfs:
#   fixture  a small tree under the tmp allocation: a file, a directory, an
#            absolute symlink to the file and a 0640 file.
#   linkfarm LINKFARM_DIR, mounted at the same guest path. The MOUNT_ROOTS
#            are bind mounted read only with symlinks=host so its absolute
#            links resolve.
# Per lower, the guest reads, follows a link, overwrites a file, creates a
# file and removes a link; it must see its own changes. The host side must not
# change: a listing digest (name, type, size, mtime, link target) is taken
# before and after, and no new or .gvx* names may appear.
#
# Cases: "meta" adds symlinks=host,perms=host and --user=host; "scratch"
# is meta plus scratch (writes allowed where the host would deny); "plain"
# uses the defaults. With bin/rungvx-upstream: "up" is its overlay syntax
# (src=DIR, no driver), "up-perms" adds perms=host, --umask host and
# --user=<uid>:<gid> (upstream may reject perms= on an overlay).
#
# Writes on the host only in a fresh directory under the tmp allocation (the
# fixture), removed at exit. LINKFARM_DIR is only read.
#
# Output rows:
#   R case lower check rc result
#   H case lower host_unchanged=yes|no

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need RUNGVX IMAGE SAFE_TMP NO_WRITE_PREFIX MOUNT_ROOTS LINKFARM_DIR

SAFE_REAL=$(realpath -e "$SAFE_TMP") || { echo "FATAL: $SAFE_TMP missing"; exit 1; }
case "$SAFE_REAL" in "$NO_WRITE_PREFIX"/*) echo "FATAL: SAFE_TMP resolves inside $NO_WRITE_PREFIX"; exit 1 ;; esac
WD="$SAFE_REAL/p6-$(hostname -s)-$$"
case "$(realpath -m "$WD")" in "$SAFE_REAL"/*) ;; *) echo "FATAL: unsafe WD"; exit 1 ;; esac
mkdir "$WD" || exit 1
MAIN_PID=$BASHPID
trap '[ "$BASHPID" = "$MAIN_PID" ] && rm -rf -- "$WD"' EXIT
read -r -a TOPS <<<"$MOUNT_ROOTS"

FIX="$WD/fixture"
mkdir -p "$FIX/dir"
echo host-v1 >"$FIX/file"
echo inner >"$FIX/dir/inner"
echo secret >"$FIX/grp"; chmod 0640 "$FIX/grp"
ln -s "$FIX/file" "$FIX/abslink"

# digest dir -> one line describing the top level and one level below
digest() {
  find "$1" -mindepth 1 -maxdepth 2 -printf '%P %y %s %T@ %l\n' 2>/dev/null | sort | sha256sum | cut -c1-16
}

# The guest script. Args: lower path, a file to overwrite (or ""), a link to
# remove, a file to stat for its owner.
INNER='L=$1 F=$2 K=$3 S=$4
r() { n=$1; shift; o=$("$@" 2>&1); c=$?; printf "R\t%s\t%s\t%s\t%s\t%s\n" "$CASE" "$LOWER" "$n" "$c" "$(printf "%s" "$o" | tr "\n" " " | cut -c1-120)"; }
r count sh -c "ls -A \"$L\" | wc -l"
r readlink readlink "$K"
r follow sh -c "ls \"$K/\" 2>/dev/null | head -2 || cat \"$K\""
r owner stat -c "%U:%G %a" "$S"
r read_owned sh -c "head -c 20 \"$S\" >/dev/null && echo ok"
if [ -n "$F" ]; then
  r overwrite sh -c "echo guest-v2 >\"$F\" && cat \"$F\""
fi
r create sh -c "echo new >\"$L/.p6_new\" && cat \"$L/.p6_new\""
r new_owner sh -c "stat -c %u:%g:%a \"$L/.p6_new\"; id -u; id -g"
r remove_link sh -c "rm \"$K\" && { test -L \"$K\" && echo still-there || echo gone; }"
r count_after sh -c "ls -A \"$L\" | wc -l"'

run_case() { # case lower_label lower_path file link stat
  local cas=$1 label=$2 lower=$3 file=$4 link=$5 st=$6 before after extra=() user=()
  local ovl="type=overlay,src=$lower,dst=$lower,driver=hostfs" bin=$RUNGVX
  case $cas in
    meta|scratch)
      ovl+=",symlinks=host,perms=host"; user=(--user=host --umask host)
      [ "$cas" = scratch ] && ovl+=",scratch"
      for t in "${TOPS[@]}"; do extra+=(--mount "type=bind,src=$t,dst=$t,readonly,symlinks=host,perms=host"); done ;;
    plain)
      for t in "${TOPS[@]}"; do extra+=(-v "$t:$t:ro"); done ;;
    up|up-perms)
      # Upstream syntax: a host path src without driver=.
      bin=$RUNGVX_UP; ovl="type=overlay,src=$lower,dst=$lower"
      if [ "$cas" = up-perms ]; then
        ovl+=",perms=host"; user=(--umask host --user="$(id -u):$(id -g)")
        for t in "${TOPS[@]}"; do extra+=(--mount "type=bind,src=$t,dst=$t,readonly,perms=host"); done
      else
        for t in "${TOPS[@]}"; do extra+=(-v "$t:$t:ro"); done
      fi ;;
  esac
  before=$(digest "$lower")
  "$bin" run -net=none "${user[@]}" "${extra[@]}" --mount "$ovl" \
    -e "CASE=$cas" -e "LOWER=$label" "$IMAGE" sh -c "$INNER" sh "$lower" "$file" "$link" "$st" </dev/null 2>&1 |
    grep -Ev 'platform=' | head -20
  after=$(digest "$lower")
  local same=yes
  [ "$before" = "$after" ] || same=no
  [ -e "$lower/.p6_new" ] && same=no
  [ -n "$(find "$lower" -mindepth 1 -maxdepth 1 -name '.gvx*' -newer "$WD" 2>/dev/null)" ] && same=no
  printf 'H\t%s\t%s\thost_unchanged=%s\n' "$cas" "$label" "$same"
}

LINK=$(find "$LINKFARM_DIR" -maxdepth 1 -type l -xtype d 2>/dev/null | sort | head -1)
STATF=$(find "$LINKFARM_DIR" -maxdepth 1 -type f 2>/dev/null | sort | head -1)
echo "LINKFARM_DIR=$LINKFARM_DIR LINK=${LINK:-none} STATF=${STATF:-none}"
echo "# R case lower check rc result; H case lower host_unchanged"
CASES="meta scratch plain"
[ -x "$RUNGVX_UP" ] && CASES+=" up up-perms"
for cas in $CASES; do
  run_case "$cas" fixture "$FIX" "$FIX/file" "$FIX/abslink" "$FIX/grp"
  [ -n "$LINK" ] && run_case "$cas" linkfarm "$LINKFARM_DIR" "" "$LINK" "${STATF:-$LINKFARM_DIR}"
done
[ "$(cat "$FIX/file")" = host-v1 ] && echo "fixture file content unchanged" || echo "FAIL: fixture file changed"
