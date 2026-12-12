# gvx evaluation fork

This fork evaluates gvx as an unprivileged sandbox runner on Linux workstations that work out of large shared NFS trees, compared with rootless Docker and the bare host. It also carries patches that close the gaps found.

## Branches

- Feature branches start from the tested upstream tag and hold one change each, ready for an upstream PR. Current base: upstream tag `v0.36.10002026113000` (has all five PRs #373 to #377, and #388, which fixes the KVM startup regression #383 and makes Linux `--backend=auto` pick systrap). The v0.35 `eval` is tag `eval-v35`; the v0.34 `eval` is tag `eval-v34`; the v0.31 `eval` is kept as `eval-v31`; the pre-squash v0.34 `eval` (which the commit ids in STATUS.md point into) is tag `eval-v34-presquash`. Old per-patch branches were deleted after the squash; the backlog names below are the original patch names.
- `eval` = the upstream tag + this file + `eval/` + merges of the feature branches. Build and test from `eval`. Never send it upstream. Rebuild it from scratch when moving to a new upstream tag.
- Upstream PR branches: merged in v0.35: `pr/kvm` (#373), `pr/hostfs-symlinks` (#374), `pr/user-host` (#375), `pr/overlay-host-lower` (#377). Merged in v0.36 (squash `6ff24a60`, with maintainer fixes): `pr/hostfs-nfs-perf` (#376). The merged `pr/*` branches are deleted. Merged 2026-12-12: `gpu-ext` (#452, merge `8bd99ed7`, with a maintainer fix commit `af69ede0`); `gpu-ext` on the fork now points at that merge, so `eval/build.sh` builds the shipped code into `bin/rungvx-ext`. Superseded prototype: `gpu-nvproxy` (issue #380). Drafts of their descriptions live in `eval/pr-drafts/` (git-ignored locally).
- `upstream` remote: https://github.com/gfire-sigs/gvx

## Workflow (two machines)

1. Dev machine (macOS): write the change, then check it builds and vets for Linux:
   `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build ./...` and `GOOS=linux go vet ./pkg/gvx/... ./pkg/rungvx/... ./pkg/sentry/fsimpl/hostfs/...`.
   Run the unit tests of the touched packages that run on the dev OS.
2. Commit, and push only after the owner says so.
3. Test host (bare-metal Linux, KVM available): pull `eval`, run `eval/build.sh`, run the phase scripts, paste the output back. Every result is tied to the commit printed in its header.

## Rules

- No site, employer, host, path, group, image or user names in the repo, commit messages or this file. Site details live only in `eval/site.env`, which is git-ignored.
- Commits are authored by the repo owner. No co-author or tool attribution lines.
- Ask before any push.
- Feature branches carry unit tests for what they change.
- Eval scripts write only under the realpath of `SAFE_TMP`, refuse to run if it resolves inside `NO_WRITE_PREFIX`, mount everything else read only, and clean up on exit.
- `rungvx` started without a terminal needs `</dev/null` as stdin, or it stops on SIGTTIN.
- Label findings as measured, source (read in the code) or inference.

## Test environment profile

- Ubuntu 22.04, kernel 6.8, 32 threads, 128 GiB, bare metal, `/dev/kvm` usable by the logged-in user, THP `madvise`.
- Landlock, Yama `ptrace_scope=0`, AppArmor. User cgroup delegates `io memory pids` only (no `cpu`).
- NFSv3 `sec=sys`. Top-level directories are autofs. Project trees are link farms of absolute symlinks into automounted storage. Access is granted through supplementary groups (up to 300 per user) and setgid group directories.
- Rootless Docker 29.8 with `bind-propagation=rslave`, runc, overlay2, slirp4netns, no subuid/subgid range.

## Findings at v0.31.10002026113000 (systrap backend)

- Absolute (and mount-escaping relative) host symlinks in bind mounts are hidden from listings and return EACCES on lookup; renaming a directory that holds one fails. Gate: `validateSymlinkTarget` (`pkg/sentry/fsimpl/hostfs/workspace_open.go`), called from `entryFromInfoAt`, `classifyDirEntryLocked` and `scanDirHostSymlinksLocked`. Link-farm trees and shell environment bootstraps fail.
- Host files are created 0600 and directories 0700; guest mode, owner and symlinks live only in `.gvx_meta` (`workspace_open.go`, `inode_unix.go`). Guest chmod/chown/chgrp never reach the host.
- Unrecorded host files appear as `root:root`, so non-root guests are denied on group-owned paths (`workspace_lookup.go`, `effectiveAttr`).
- Startup 31 ms vs 387 ms for rootless Docker. Idle sandbox 40 MiB PSS, nothing resident between runs. `--cpus` and `--memory` enforced without cgroup delegation.
- Relative to the host: CPU-bound ~1.0x; fork/exec 2.4x; small syscalls 1.9x; cold `go build` 3.3x; NFS file create 1.44x; NFS throughput equal.
- Host-side changes visible within one 200 ms poll; 2 of 83 polls showed a stat size that disagreed with the bytes read.
- Automounts work (gvx shares the host mount namespace).

## Status

See eval/STATUS.md for current state, results and next steps. Update it at the end of every work session.

## Patch backlog

1. `kvm-backend`: expose the vendored upstream KVM platform (`pkg/sentry/platform/kvm`) as `--backend=kvm`. Done. Stacked branch `kvm-auto` adds `--backend=auto` (the default): KVM on bare metal with a usable `/dev/kvm`, else systrap. `--backend=kvm` or `systrap` still forces one.
2. `hostfs-absolute-symlinks`: opt-in `symlinks=host` mount mode; host links shown verbatim and resolved in the guest mount view. See eval/specs/hostfs-absolute-symlinks.md.
3. Replaced at v0.34 by upstream `perms=host` and `--umask`. Kept on top: `gvx-user-host` (`--user=host`: host uid, gid and all supplementary groups) and `hostfs-perm-host-symlinks` (stacked on `hostfs-absolute-symlinks-v34`; `perms=host,symlinks=host` creates guest links verbatim on the host, absolute and escaping included; upstream rejects them with EACCES).
4. `hostfs-create-lookup`: create-first instead of lookup-then-create, and the new file's metadata read from the client cache. Measured at v0.31 with mountstats: create is CREATE + SETATTR, 2 NFS RPCs, as on the host (was 4; upstream v0.34 is also 4). See eval/specs/hostfs-create-lookup.md.
5. `hostfs-sweep-names`: list names only in the startup sweeps (NFSv3 left entry types unknown, so each start stat-ed the whole mount root).
6. `hostfs-unlink-cached`: stacked on `hostfs-create-lookup`; with `perms=host` unlink reads the client attribute cache.
7. `hostfs-dirent-buffer`: 8 KiB getdents chunks on Linux so the NFS client keeps READDIRPLUS; the first listing of 2000 new files 469 -> about 200 us per entry.
8. Replaced at v0.34 by the upstream overlay with a host directory lower. Kept on top: `hostfs-overlay-lower-opts` (stacked on `hostfs-absolute-symlinks-v34`): `symlinks=` and `perms=host` on that lower. Stacked on it, `hostfs-overlay-scratch`: `scratch` grants guest writes anywhere in the overlay while reads keep the lower's permissions.
9. `gpu-nvproxy` (prototype): `--gpus=all` registers the vendored nvproxy (build tag `nvproxy`), host NVIDIA devices through a pinned /dev descriptor and Landlock device mounts. `--gpu-driver-version` picks a close nvproxy ABI. Tested by eval/phase8-gpu.sh.
