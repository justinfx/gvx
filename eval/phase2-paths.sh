#!/usr/bin/env bash
# Phase 2: paths, symlinks, autofs and an environment bootstrap. Host vs rootless Docker vs gvx.
#
# Read only. All mounts are :ro and nothing is written on the host, except
# that touching an unmounted $AUTOFS_PREFIX path makes autofs mount it (the same as any
# normal access).
#
# Usage:
#   ./phase2-paths.sh 2>&1 | tee phase2.txt

set -u

. "$(cd "$(dirname "$0")" && pwd)/lib.sh"
need RUNGVX IMAGE SAFE_TMP MOUNT_ROOTS LINKFARM_DIR LINKFARM_SCAN AUTOFS_PREFIX TOOL_DIR ENV_BOOTSTRAP ENV_RESOLVE TOOL_NAME
BASE=$LINKFARM_DIR
read -r -a TOPS <<<"$MOUNT_ROOTS"

sec() { printf '\n=== %s ===\n' "$1"; }

sec "setup"
echo "BASE=$BASE"
for t in "${TOPS[@]}"; do findmnt -n -o TARGET,FSTYPE "$t" | sed 's/^/top /'; done
echo "host nfs mounts: $(findmnt -t nfs,nfs4 -n | wc -l)"

echo "collecting unmounted $AUTOFS_PREFIX automount targets from symlinks (lstat only, max 60s)..."
mapfile -t CANDS < <(timeout 60 find "$BASE" "$LINKFARM_SCAN" -maxdepth 3 -type l -printf '%l\n' 2>/dev/null \
  | grep -oE "^$AUTOFS_PREFIX/[^/]+" | sort -u | while read -r d; do findmnt -n "$d" >/dev/null || echo "$d"; done | head -8)
echo "unmounted candidates: ${CANDS[*]:-none}"
next_cand() { if [ "${#CANDS[@]}" -gt 0 ]; then CAND=${CANDS[0]}; CANDS=("${CANDS[@]:1}"); else CAND=""; fi; }

INNER=$(cat <<'EOF'
r() { n=$1; shift; s=$(date +%s%N); o=$("$@" 2>&1); c=$?; e=$(date +%s%N)
      printf 'R\t%s\t%s\t%s\t%s\t%s\n' "$TAG" "$n" "$c" "$(( (e-s)/1000000 ))ms" "$(printf '%s' "$o" | tr '\n' ' ' | cut -c1-140)"; }
r mounts_nfs sh -c "grep -cE ' nfs4? ' /proc/mounts"
r base_count sh -c "ls -A '$BASE' | wc -l"
r base_links sh -c "find '$BASE' -maxdepth 1 -type l | wc -l"
: "${LINK:?}"
r readlink readlink "$LINK"
r follow_link sh -c "ls '$LINK/' | head -3"
r follow_stat stat -L -c '%F %u:%g %a' "$LINK"
r tmp_realpath realpath "$SAFE_TMP"
r tmp_list sh -c "ls '$SAFE_TMP' | head -3"
if [ -n "$CAND" ]; then r autofs_trigger sh -c "ls '$CAND' | head -2"; r autofs_mounted sh -c "grep -c ' $CAND ' /proc/mounts"; fi
r tool_dir ls -d "$TOOL_DIR"
r env_bootstrap_readable test -r "$ENV_BOOTSTRAP"
r env_resolve bash -O expand_aliases -c "source '$ENV_BOOTSTRAP'
$ENV_RESOLVE >/tmp/env.out 2>&1; rc=\$?
echo \"rc=\$rc which=\$(command -v $TOOL_NAME)\"; [ \$rc = 0 ] || tail -3 /tmp/env.out; exit \$rc"
EOF
)

results=()
case_run() {
  local tag=$1; shift
  printf -- '--- %s (autofs candidate: %s) ---\n' "$tag" "${CAND:-none}"
  local out
  out=$(timeout 300 "$@" </dev/null 2>&1)
  local rc=$?
  printf '%s\n' "$out" | grep -v '^R	' | sed 's/^/  /' | head -15
  printf '%s\n' "$out" | grep '^R	'
  echo "  [runtime rc=$rc]"
  [ -n "$CAND" ] && echo "  host_sees_candidate_mounted=$(findmnt -n "$CAND" >/dev/null && echo yes || echo no)"
  results+=("$out")
}

# One link for every runtime: the first by name whose target is a directory on
# the host, so listing order cannot pick different links per runtime.
LINK=$(find "$BASE" -maxdepth 1 -type l -xtype d 2>/dev/null | sort | head -1)
echo "LINK=$LINK"
ROMOUNTS=()
for t in "${TOPS[@]}"; do ROMOUNTS+=(-v "$t:$t:ro"); done
RSLAVE=()
for t in "${TOPS[@]}"; do RSLAVE+=(--mount "type=bind,src=$t,dst=$t,readonly,bind-propagation=rslave"); done
SYMHOST=()
for t in "${TOPS[@]}"; do SYMHOST+=(--mount "type=bind,src=$t,dst=$t,readonly,symlinks=host"); done
ENVS=(-e "BASE=$BASE" -e "LINK=$LINK" -e "SAFE_TMP=$SAFE_TMP" -e "TOOL_DIR=$TOOL_DIR" -e "ENV_BOOTSTRAP=$ENV_BOOTSTRAP" -e "ENV_RESOLVE=$ENV_RESOLVE" -e "TOOL_NAME=$TOOL_NAME" -e "USER=${USER:-$(id -un)}" -e "HOME=/tmp")

sec "docker (default bind)"
next_cand
case_run docker docker run --rm --pull=never "${ENVS[@]}" -e TAG=docker -e "CAND=$CAND" "${ROMOUNTS[@]}" "$IMAGE" bash -c "$INNER"

sec "docker (rslave propagation)"
next_cand
case_run docker-rslave docker run --rm --pull=never "${ENVS[@]}" -e TAG=docker-rslave -e "CAND=$CAND" "${RSLAVE[@]}" "$IMAGE" bash -c "$INNER"

sec "gvx"
next_cand
case_run gvx "$RUNGVX" run "${ENVS[@]}" -e TAG=gvx -e "CAND=$CAND" "${ROMOUNTS[@]}" "$IMAGE" bash -c "$INNER"

sec "gvx (symlinks=host)"
next_cand
case_run gvx-symhost "$RUNGVX" run "${ENVS[@]}" -e TAG=gvx-symhost -e "CAND=$CAND" "${SYMHOST[@]}" "$IMAGE" bash -c "$INNER"

sec "host (last, so it doesn't pre-trigger autofs for the others)"
next_cand
case_run host env TAG=host BASE="$BASE" LINK="$LINK" CAND="$CAND" SAFE_TMP="$SAFE_TMP" TOOL_DIR="$TOOL_DIR" ENV_BOOTSTRAP="$ENV_BOOTSTRAP" ENV_RESOLVE="$ENV_RESOLVE" TOOL_NAME="$TOOL_NAME" bash -c "$INNER"

sec "summary (rc / time)"
printf '%s\n' "${results[@]}" | awk -F'\t' '$1=="R"{v[$2,$3]=$4"/"$5; if(!($3 in seen)){seen[$3]=1; ops[++n]=$3}}
  END{ split("host docker docker-rslave gvx gvx-symhost",T," "); printf "%-15s","op"; for(i=1;i<=5;i++) printf "%-16s",T[i]; print "";
       for(j=1;j<=n;j++){ printf "%-15s",ops[j]; for(i=1;i<=5;i++){x=v[T[i],ops[j]]; printf "%-16s",(x==""?"-":x)} print "" } }'
