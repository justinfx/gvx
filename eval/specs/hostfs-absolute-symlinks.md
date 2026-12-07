# Spec: hostfs `symlinks=host` mode (expose host symlinks verbatim)

Branch: `hostfs-absolute-symlinks`, cut from the upstream tag `v0.31.10002026113000` (commit 695fbb7). Merge into `eval` afterwards.
Line numbers refer to that tag. Re-check them before editing.

Evidence labels used below:
- **source**: read in the code at the tag.
- **measured**: observed on the test host.
- **inference**: reasoned from source, not yet run.

## 1. Goal

Add an opt-in `symlinks=host` mount mode for hostfs directory mounts on Linux. In this mode a host symbolic link whose target is absolute, or relative but leaving the mount, is shown to the guest as an ordinary symbolic link. The guest sees the target string exactly as the host stores it. The Sentry VFS resolves it in the guest mount namespace, as a normal container does. The host side still never follows any link.

Use case: shared trees that are link farms of absolute links into other trees. The user mounts both trees at their host paths:

```
rungvx run \
  --mount type=bind,src=/projects,dst=/projects,readonly,symlinks=host \
  --mount type=bind,src=/storage,dst=/storage,readonly,symlinks=host \
  IMAGE ...
```

`/projects/base/shots -> /storage/demo/shots` then resolves inside the guest to the `/storage` mount.

Default behaviour (no `symlinks=` option, `virtual`, `contained`) must not change.

## 2. Current behaviour, traced (source)

The finding in `CLAUDE.md` names `classifyContainedTarget` (`symlink_rules.go:152`, the `/` check at line 156). That function does **not** hide host links. It only decides whether a guest-created link may be written to the host, and whether a host link may stay native across a rename (through `hostSymlinkSafeAtLocked`, line 424). The gate that hides host links is a different function:

`pkg/sentry/fsimpl/hostfs/workspace_open.go:578` `validateSymlinkTarget(linkRelPath, target string) error`. It returns `ErrPathTraversal` when the target starts with `/`, or when `path.Clean(path.Join(path.Dir(linkRelPath), target))` is `..` or starts with `../`. Any other relative target passes, including depth-reducing ones such as `a/b -> ../c`. That matches the measured fact that relative contained links work.

`ErrPathTraversal` becomes `EACCES` in `translateHostError` (`errors.go:39-40`). `translateLookupError` (`errors.go:80`) passes it through.

`validateSymlinkTarget` has exactly three callers on host links:

| # | Caller | File:line | Effect today for absolute or escaping targets |
|---|---|---|---|
| A | `entryFromInfoAt` | `workspace_lookup.go:360-362` | returns `ErrPathTraversal`, so every lookup of the name fails with `EACCES` |
| B | `classifyDirEntryLocked` | `workspace_lookup.go:533-542` (check at 539) | `keep=false`: the entry is silently dropped from listings |
| C | `scanDirHostSymlinksLocked` | `symlink_demote.go:191-194` | returns `ErrPathTraversal`: renaming any directory that contains such a link fails with `EACCES` |

How each guest operation reaches them:

| Guest operation | Path through the code | Result today |
|---|---|---|
| `readdir` / `getdents` | `dirFD.load` (`directory.go:130`) -> `Workspace.listDir` -> `listDirLocked` (`workspace_lookup.go:459`) -> `classifyDirEntryLocked` | link missing (B) |
| lookup / walk of a component | `stepLocked` (`vfs_lookup.go:103`) -> `lookupChildLocked` (`vfs_lookup.go:36`) -> `Workspace.lookupIn` (`dirpin.go:347`) -> `entryFromInfoAt` (`dirpin.go:378`) | `EACCES` (A) |
| `stat`, `lstat` | `resolveLocked` (`vfs_lookup.go:168`) -> same lookup | `EACCES` (A) |
| revalidation | `refreshLocked` (`vfs_lookup.go:72`) -> `lookupPath` (`dirpin.go:383`) -> `lookupIn` | `EACCES` (A) |
| `readlink` | `ReadlinkAt` (`vfs_lookup.go:247`) -> `resolveLocked` | `EACCES` (A) |
| `open` (follow) | `stepLocked` would call `rp.HandleSymlink` (`vfs_lookup.go:139-141`), but the lookup fails first | `EACCES` (A) |
| `open` with `O_NOFOLLOW` | lookup fails first; if it succeeded, `dentry.open` default branch returns `ELOOP` (`vfs_open.go:219-223`) | `EACCES` (A) |
| `unlink` | `unlinkLast` (`workspace_mutate.go:559`) -> `lookupLocked` -> `lookupProbeLocked` (`workspace_lookup.go:279`) -> `entryFromInfo` | `EACCES` (A) |
| `rename` of the link | `renameHostEntryLocked` (`workspace_mutate.go:142`) -> `probeRenameSourceLocked` (`workspace_mutate.go:121`, `entryFromInfoAt` at 131) | `EACCES` (A) |
| `rename` onto the link | `lookupProbeLocked(newRel)` (`workspace_mutate.go:207`) | `EACCES` (A) |
| `rename` of a directory holding the link | `scanDirHostSymlinksLocked` | `EACCES` (C) |
| `RENAME_EXCHANGE` | `refreshExchangeEntryLocked` (`rename_flags.go:129`, `entryFromInfoAt` at 150) | `EACCES` (A) |
| `link` (hard link) | `Workspace.link` (`workspace_mutate.go:449`) rejects any non-regular source with `errNotPermitted` before reaching A | `EPERM` (unchanged by this patch) |
| `rmdir` of a directory holding only such links | `purgeEmptyDirLocked` (`clutter.go:159`) -> `listDirLocked` sees it empty, host `rmdirat` then fails | `ENOTEMPTY` from the host, after the guest saw an empty directory |
| embedder `Workspace.Readlink` / `Stat` / `ReadDirChildren` (used by the local rpcfs client, `pkg/gvx/rpcfs_local.go:238,439`) | `lookup` / `listDir` | `EACCES` / missing |

Other filters, unchanged by this patch:
- Hidden names: `classifyDirEntryLocked` drops `hostKindOther` and `hiddenByName` entries (`workspace_lookup.go:514`) and reserved root names (`:511`) before the symlink check. `locateIn` marks them `hidden`, and lookups return not-exist.
- Shadowing: a `.gvx_meta` virtual record with the same guest name hides the host link (`workspace_lookup.go:535`, and `virtualIn` / `virtualAtLocked` win in `lookupIn` and `lookupProbeLocked`).
- `.gvx_meta` records for host links hold only uid, gid, ctime and xattrs. `Symlink` stays empty; the target always comes from the host (`effectiveSymlinkAttr`, `workspace_lookup.go:311`; `setAttr`, `workspace_open.go:385-395`; `xattr.go:165-169`).

### 2.1 Claim check: the host never follows links (source)

The claim holds on Linux for every host call in hostfs. Details:

| Host call | Where | Why it does not follow |
|---|---|---|
| all opens | `hostOpenat` (`openat_linux.go:30-58`) | `openat2` with `RESOLVE_BENEATH \| RESOLVE_NO_SYMLINKS`. On `ENOSYS` (kernel < 5.6) and on Android it falls back to plain `openat`; every caller passes one path component and `O_NOFOLLOW` (see next rows), so the fallback does not follow either. `EXDEV` maps to `ErrPathTraversal`. |
| directory walk | `walkParent` (`inode_unix.go:141-174`) | one component at a time, `O_DIRECTORY\|O_NOFOLLOW`; rejects `..` components; a link gives `ErrPathTraversal` via `isLinkRefusal` |
| `openDirAt`, `openDir` | `inode_unix.go:207-223`, `297-310` | `O_DIRECTORY\|O_NOFOLLOW`, `checkChildName` rejects `/`, `.`, `..` |
| `openChildAt`, `open` -> `openIn` | `inode_unix.go:256-295` | `O_NOFOLLOW`; `fstat` then rejects anything not regular |
| `readDirAt`, watcher reopen, `O_TMPFILE` | `readdir_unix.go:56`, `watcher_unix.go:32`, `tmpfile_linux.go:39` | open `"."` of an already pinned directory with `O_NOFOLLOW` |
| `lstatAt`, `lstat` | `lstatatInfo` (`inode_linux.go:49-51`) | `statx` with `AT_SYMLINK_NOFOLLOW\|AT_NO_AUTOMOUNT` |
| `fstatDir`, `fstat` | `fstatInfo` (`inode_linux.go:55-57`) | `AT_EMPTY_PATH` on an open descriptor |
| `readlinkAt`, `readlink` | `readlinkIn` (`inode_unix.go:529`) | `readlinkat` never follows the final component |
| `unlinkAt`, `rmdirAt`, `renameAt`, `rename`, exchange | `inode_unix.go:436,463,476-479`, `rename_flags_linux.go:25` | `unlinkat`, `renameat`, `renameat2(RENAME_EXCHANGE)` act on the link itself |
| `linkAt`, `link` | `inode_unix.go:466-474` | `linkat` with flags 0 (no `AT_SYMLINK_FOLLOW`) |
| `symlinkAt` | `inode_unix.go:504` | creates; never resolves the target |
| `chtimesAt`, `chtimes` | `inode_unix.go:589` | `utimensat` with `AT_SYMLINK_NOFOLLOW` |
| xattrs | `xattr_linux.go:90-110` | only on the pinned directory descriptor or a regular file opened through `openChildAt`; never on a link |
| `.gvx_meta`, `.gvx_meta.lock` | `metastore.go:279-857` | `openChildAt` / `open` on the metadata root, so the same `O_NOFOLLOW` rules |
| `statfs` | `statfs_linux.go:30` | `fstatfs` on the root descriptor |

Two intended exceptions, both before the root is pinned and outside this feature: mount source resolution (`filepath.EvalSymlinks` in `pkg/gvx/mounts.go:1220,1276` and `splitSingleFile`, `single_file.go:135`) follows links in the *source path* given on the command line, as Docker does.

Consequence: exposing a host link to the guest adds no host-side path resolution. The only new work on the host is `readlinkat` and `statx(AT_SYMLINK_NOFOLLOW)` on the link, which hostfs already does today before it hides the link.

## 3. Design

### 3.1 Mode

Add a third value to the existing `symlinks=` option and `SymlinkMode` type: `host`.

- `hostfs.SymlinkHost SymlinkMode = "host"` and `gvx.SymlinkHost SymlinkMode = "host"`.
- Name rationale: it describes whose links the guest sees (the host's, verbatim). It does not mean the host resolves them. The docs must say so in one sentence. Alternative names are listed in section 11.

### 3.2 Visibility rule

In `host` mode every host symbolic link that is otherwise visible (not hidden by name, not a reserved root name, not shadowed by a `.gvx_meta` virtual record) is shown to the guest, whatever its target. The only target refused is the empty string (Linux cannot store one; the check is defensive). The guest gets the host target string unchanged.

In `virtual` and `contained` modes the rule stays `validateSymlinkTarget(rel, target) == nil`.

### 3.3 Guest-created symbolic links in `host` mode

Decision: identical to `contained`. A guest `symlink(2)` whose target passes `canMaterializeSymlinkLocked` (relative, contained, non-depth-reducing, no traversal of unsafe host links) becomes a real host link via `symlinkat`. Every other target (absolute, escaping, interior `..`, reserved names) stays a virtual record in `.gvx_meta`.

Justification:
- A user who picks `host` works on a real shared tree and expects relative links made in the guest to exist for host tools. `contained` already provides that, and its checks are tested (`symlink_contained_test.go`).
- The guest must not be able to plant a host link whose host-side resolution leaves the mount. Host processes (shells, backup tools, other users on the share) would follow it. This keeps the existing invariant: the guest can create only host links that are safe for host processes.
- On a read-only mount nothing is created: `checkWritableLocked` (`workspace_open.go:33`) returns `ErrReadOnly` -> `EROFS` first.

This is a one-condition change in `canMaterializeSymlinkLocked`. Section 11 lists the alternatives for the owner.

### 3.4 Rename and exchange of host links in `host` mode

Today a host link that is not "safe at its destination" is demoted: a virtual record is written to `.gvx_meta`, flushed, and the host link is unlinked (`demoteSingleSymlinkRenameLocked`, `symlink_demote.go:452`; `demoteCandidatesInPlaceLocked`, `:281`). That protects host processes from a link whose host-side resolution changes when it moves.

New rule in `host` mode:
- **Absolute target**: the link stays native on every rename, directory rename and exchange. Moving it does not change what it resolves to on the host, because the target does not depend on the link's location. Only the existing destination-name checks still apply (`destLeaf == destName` and `validPlainComponentLocked`); if those fail, the existing demotion path runs.
- **Relative target that escapes the mount**: unchanged containment logic. `hostSymlinkSafeAtLocked` fails, so the link is demoted to a virtual record at the destination (single rename) or before the move (directory rename, exchange). The guest view is unchanged (same name, same target string). The host loses the native link. This keeps the guest from changing the host-side resolution of a relative link.
- **Relative contained target**: unchanged (existing behaviour).
- Directory rename that contains links: the `validateSymlinkTarget` refusal at `symlink_demote.go:191` is replaced by the visibility rule, so in `host` mode it no longer fails with `EACCES`. Absolute links pass; escaping relative links become demotion candidates; links in hidden or shadowed subtrees keep the existing rule (unsafe means `ErrPathTraversal`).

### 3.5 Other operations in `host` mode

| Operation | Behaviour | Code change needed |
|---|---|---|
| `readdir` | link listed, `DT_LNK` (`direntType`, `directory.go:105`), host inode number | rule B |
| lookup, `lstat` | `S_IFLNK\|0777`, size = host `st_size` (target length), host inode | rule A |
| `stat` / open with follow | Sentry follows the target in the guest namespace (`vfs_lookup.go:139-141`, `171-174`) | none beyond A |
| `readlink` | host target string verbatim | none beyond A |
| open with `O_NOFOLLOW` | `ELOOP` (`vfs_open.go:222`), as on Linux | none beyond A |
| `unlink` | `unlinkat` of the link on the host; target untouched; `EROFS` on read-only mounts | none beyond A |
| `rmdir` of a directory holding only such links | `ENOTEMPTY` from `purgeEmptyDirLocked` (now correct and early) | none beyond B |
| `lchown` | uid/gid stored in an identity-keyed `.gvx_meta` record with empty `Symlink` (`workspace_open.go:385-395`); `EROFS` on read-only mounts | none |
| `utimensat(AT_SYMLINK_NOFOLLOW)` | host `utimensat` with `AT_SYMLINK_NOFOLLOW` | none |
| `chmod` on a link | ignored, mode stays 0777 (existing) | none |
| `setxattr` on a link | existing behaviour (`user.*` gives `EPERM`) | none |
| hard link of a link | `EPERM` (existing limitation, Linux would allow it) | none |

### 3.6 lstat attributes

Mode `S_IFLNK|0777`. Owner `0:0` unless a `.gvx_meta` record exists for the link's host identity, which gives the recorded uid/gid (`effectiveSymlinkAttr`). This is the same owner rule as every other unrecorded host file, and it is the subject of the separate `hostfs-passthrough-writes` patch. Link ownership matters only for sticky directories and `fs.protected_symlinks`; keep it unchanged here.

### 3.7 `.gvx_meta` interactions

- A virtual record with the same guest name still wins over the host link (existing shadowing).
- A host link exposed by `host` mode gets a `.gvx_meta` record only if the guest runs `lchown` or sets an xattr on it, and only on a writable mount. The record never stores the target.
- `Workspace.VirtualSymlinks()` and `VirtualSymlinksAt` list only virtual records, so exposed host links never appear there. Demoted escaping relative links do appear (as today for `contained`).
- Read-only mounts write no metadata (`OpenOptions.ReadOnly`). Nothing in this patch writes `.gvx_meta` on a read-only mount.
- Orphan GC and `meta_read.go` already treat `hostKindSymlink` entries as live (`orphans.go:300`, `meta_read.go:159`). No change.

### 3.8 Platforms

Linux only (`runtime.GOOS == "linux"`). Android (`GOOS=android`) is excluded too; see section 11.
- `hostfs.openWorkspace` refuses `SymlinkHost` on other hosts with `hostfs: SymlinkMode "host" is supported on Linux hosts only`.
- `pkg/gvx` refuses it earlier, in `ParseMount` and in config validation, with an error that wraps `ErrInvalidConfig` where config validation reports errors.
- `ParseMount` therefore fails on macOS and Windows for `symlinks=host`. The CLI user sees the error before any mount opens.

### 3.9 Plumbing and surface

- `--mount ...,symlinks=host`: yes.
- SDK `Mount.SymlinkMode = gvx.SymlinkHost`: yes.
- SDK `Config.WorkspaceSymlinkMode = gvx.SymlinkHost`: yes, it comes for free because it goes through the same `parseSymlinkMode` and is turned into a `Mount` (`mounts.go:1196-1205`).
- `-v src:dst[:ro|rw]`: **no change.** `ParseVolume` (`mounts.go:231`) only accepts `ro` or `rw` as mode, matching the Docker short form. `contained` is also `--mount`-only. Adding options to `-v` would invent non-Docker syntax and widen the patch. `--mount` is the documented home of `symlinks=`.
- `-workspace`: **no new CLI flag.** There is no CLI flag for `contained` either. A CLI user who needs it at `/workspace` uses `--mount type=bind,src=DIR,dst=/workspace,symlinks=host` without `-workspace` (allowed: `validateMounts` only rejects a `/workspace` mount together with `WorkspacePath`).
- `rungvx mount` (live attach, `pkg/rungvx/mount_cmd.go`) serves the host tree through its own `os.Root` rpcfs server and has no `SymlinkMode`. Out of scope.
- Two mounts of one host directory must agree on the mode. The existing check at `mounts.go:1374` (`conflicting SymlinkMode settings`) covers `host` without change.
- Checkpoint/restore: the restoring caller must pass the same mode. With a different mode, restore of a dentry for an exposed link fails in `save_restore.go:528-531` with `ErrCorruption` (source). That is the same contract as `contained` today. Document it, no code.

## 4. Implementation steps

No new struct fields. `hostfs_state_autogen.go` needs no regeneration. No new host system calls; `scripts/seccomp-audit.sh` is not needed.

### 4.1 `pkg/sentry/fsimpl/hostfs/symlink_rules.go`

a. Constants (lines 42-54). Add after `SymlinkContained`:

```go
// SymlinkHost shows every host symbolic link to the guest with its host
// target string, including absolute targets and relative targets that leave
// the workspace. The Sentry resolves the target in the guest mount namespace;
// the host never follows it. Guest-created links follow SymlinkContained
// rules. Linux hosts only.
SymlinkHost SymlinkMode = "host"
```

Update the file header comment (lines 27-40) with one bullet describing host links shown in `SymlinkHost` mode.

b. `parseSymlinkMode` (lines 93-102): add `case SymlinkHost: return SymlinkHost, nil`. Update the error text to list all three values: `"hostfs: unsupported SymlinkMode %q (want %q, %q or %q)"`.

c. New function, placed after `validateGuestSymlinkTarget` (after line 115):

```go
// hostSymlinkVisible reports whether a host symbolic link at the cleaned
// workspace-relative path rel with host target string target is shown to the
// guest. SymlinkHost shows every non-empty target. Other modes show only
// targets that stay inside the workspace.
func (w *Workspace) hostSymlinkVisible(rel, target string) bool {
	if w.symlinkMode == SymlinkHost {
		return target != ""
	}
	return validateSymlinkTarget(rel, target) == nil
}
```

`w.symlinkMode` never changes after `openWorkspace` returns (`hostfs.go:290-292`), so no lock is needed.

d. New function, placed after `hostSymlinkSafeAtLocked` (after line 437):

```go
// hostSymlinkKeptAtLocked reports whether an existing host symbolic link with
// host target string target may stay a native host link when it moves to
// destRel under the host name destLeaf. In SymlinkHost mode an absolute
// target keeps its host meaning at any path, so only the destination name is
// checked. Every other case applies hostSymlinkSafeAtLocked. Callers hold w.mu.
func (w *Workspace) hostSymlinkKeptAtLocked(destRel, destLeaf, target string, overrides map[string]string, badDstLeaf map[string]struct{}) bool {
	if w.symlinkMode == SymlinkHost && strings.HasPrefix(target, "/") {
		parentRel, destName := splitParent(destRel)
		return destLeaf == destName && w.validPlainComponentLocked(parentRel, destName)
	}
	_, ok := w.hostSymlinkSafeAtLocked(destRel, destLeaf, target, overrides, badDstLeaf)
	return ok
}
```

Do **not** add the absolute shortcut inside `hostSymlinkSafeAtLocked`. `canMaterializeSymlinkLocked` also calls it for guest-created links, and those must never materialize absolute targets.

e. `canMaterializeSymlinkLocked` (line 443): change
`if w.symlinkMode != SymlinkContained || runtime.GOOS == "windows" {`
to
`if (w.symlinkMode != SymlinkContained && w.symlinkMode != SymlinkHost) || runtime.GOOS == "windows" {`.
Update its doc comment and the doc comment of `Workspace.Symlink` (`workspace_open.go:~465-470`) to say "SymlinkContained or SymlinkHost".

### 4.2 `pkg/sentry/fsimpl/hostfs/workspace_lookup.go`

a. `entryFromInfoAt`, lines 360-362. Replace
```go
if validateSymlinkTarget(rel, target) != nil {
	return entry{}, ErrPathTraversal
}
```
with
```go
if !w.hostSymlinkVisible(rel, target) {
	return entry{}, ErrPathTraversal
}
```

b. `classifyDirEntryLocked`, lines 533-542. Replace the block with:
```go
if e.kind == hostKindSymlink {
	full := joinRelPath(rel, guest)
	if w.meta.has(dirKey.withName(guest)) {
		return dirListing{}, false, false
	}
	// SymlinkHost shows every host link, so the listing needs no target.
	if w.symlinkMode != SymlinkHost {
		target, err := w.host.readlinkAt(pin.h, e.name)
		if err != nil || !w.hostSymlinkVisible(full, target) {
			return dirListing{}, false, false
		}
	}
}
```
Reason for skipping `readlinkat` in `host` mode: a listing of a link farm on NFS otherwise costs one READLINK round trip per link, and the result cannot change the decision. A link removed between `getdents` and the next lookup then shows up in the listing and fails the lookup with `ENOENT`, which is ordinary readdir behaviour. If a reviewer prefers fewer branches, this sub-step may be dropped (keep the `readlinkAt` and only swap the predicate); then drop test T8 too.

### 4.3 `pkg/sentry/fsimpl/hostfs/symlink_demote.go`

`scanDirHostSymlinksLocked`:
- Line 191: replace `if validateSymlinkTarget(subRel, target) != nil {` with `if !w.hostSymlinkVisible(subRel, target) {`. The body stays `releaseCur(); return nil, ErrPathTraversal`.
- Line 197: replace `_, safe := w.hostSymlinkSafeAtLocked(destSubRel, e.name, target, overrides, badDstLeaf)` with `safe := w.hostSymlinkKeptAtLocked(destSubRel, e.name, target, overrides, badDstLeaf)`.
- Update the doc comment (lines 93-104): "Any host symlink that the mode does not show, or that is hidden ... causes ErrPathTraversal".

The rest of the function is unchanged. In `host` mode an escaping relative link that is visible and not shadowed becomes a candidate and is demoted by `demoteCandidatesInPlaceLocked`.

### 4.4 `pkg/sentry/fsimpl/hostfs/workspace_mutate.go`

`renameHostEntryLocked`, `case hostKindSymlink`, line 244. Replace
`_, safe = w.hostSymlinkSafeAtLocked(newRel, dstLeaf, src.attr.Symlink, nil, badDstLeaf)`
with
`safe = w.hostSymlinkKeptAtLocked(newRel, dstLeaf, src.attr.Symlink, nil, badDstLeaf)`.

### 4.5 `pkg/sentry/fsimpl/hostfs/rename_flags.go`

`exchangeLocked`, lines 238 and 258. Replace
`} else if _, safe := w.hostSymlinkSafeAtLocked(bRel, bDestLeaf, a.attr.Symlink, overrides, badDstLeaf); !safe {`
with
`} else if !w.hostSymlinkKeptAtLocked(bRel, bDestLeaf, a.attr.Symlink, overrides, badDstLeaf) {`
and the mirrored line 258 with `aRel, aDestLeaf, b.attr.Symlink`.

After 4.3-4.5, `hostSymlinkSafeAtLocked` has one direct caller left (`canMaterializeSymlinkLocked`) plus the one inside `hostSymlinkKeptAtLocked`. Run `grep -n hostSymlinkSafeAtLocked pkg/sentry/fsimpl/hostfs/*.go` to confirm no other direct callers remain outside tests.

### 4.6 `pkg/sentry/fsimpl/hostfs/hostfs.go`

a. `OpenOptions.SymlinkMode` doc comment (lines ~352-357): add one sentence for `SymlinkHost` ("shows every host symbolic link with its host target; Linux only").

b. `openWorkspace` (line 522). Directly after the existing `parseSymlinkMode(opts.symlinkMode)` check at line 523-525, add:
```go
if opts.symlinkMode == SymlinkHost && runtime.GOOS != "linux" {
	return nil, fmt.Errorf("hostfs: SymlinkMode %q is supported on Linux hosts only", SymlinkHost)
}
```
`runtime` and `fmt` are already imported in `hostfs.go` (check). Use `runtime.GOOS`, not `opts.hostOS`: `hostOS` is a test override for clutter rules and must not unlock the mode on macOS.

The single-file refusal (lines 537-539 and 626-628) already rejects any non-empty mode, including `host`. No change.

### 4.7 `pkg/gvx/mounts.go`

a. Constants (lines 71-84): add
```go
// SymlinkHost shows every host symbolic link of the mount to the guest with
// its host target string, including absolute targets. The guest resolves the
// target in its own mount namespace, so mount the target trees at the same
// guest paths. Guest-created links follow SymlinkContained. Linux hosts only.
SymlinkHost SymlinkMode = "host"
```

b. `parseSymlinkMode` (lines 86-95): add `case SymlinkHost: return SymlinkHost, nil`; error text lists three values.

c. New helper next to it:
```go
// checkSymlinkModeHost rejects SymlinkHost on hosts other than Linux.
func checkSymlinkModeHost(mode SymlinkMode) error {
	if mode == SymlinkHost && runtime.GOOS != "linux" {
		return fmt.Errorf("SymlinkMode %q is supported on Linux hosts only", SymlinkHost)
	}
	return nil
}
```
`runtime` is already imported (line 26).

d. `hostfsSymlinkMode` (lines 97-102): map `SymlinkHost` to `hostfs.SymlinkHost`. Use a switch with the default returning `hostfs.SymlinkVirtual`.

e. `Mount.SymlinkMode` doc (lines 178-182): mention `SymlinkHost`.

f. `ParseMount`, `case "symlinks"` (lines 377-389): after the `parseSymlinkMode` check add
```go
if serr := checkSymlinkModeHost(SymlinkMode(val)); serr != nil {
	return Mount{}, fmt.Errorf("gvx: invalid mount %q: %w", spec, serr)
}
```
Update the `ParseMount` doc comment (line 309-312) to list `symlinks`.

g. `Config.validateMounts`, `WorkspaceSymlinkMode` block (lines 649-656): after the `parseSymlinkMode` check add `checkSymlinkModeHost(c.WorkspaceSymlinkMode)` wrapped as `fmt.Errorf("%w: WorkspaceSymlinkMode: %w", ErrInvalidConfig, err)`.

h. `Mount.validate`, SymlinkMode block (lines 896-909): after `parseSymlinkMode` add `if err := checkSymlinkModeHost(m.SymlinkMode); err != nil { return err }`. The caller already wraps with `ErrInvalidConfig` (confirm by reading the caller of `m.validate()` in `validateMounts`).

i. `validateHostMountPlacements` (line 1289) and `openMountsWithMode` (line ~1604) need no change.

### 4.8 `pkg/gvx/config.go`

`WorkspaceSymlinkMode` doc (lines 426-429): mention `SymlinkHost`.

### 4.9 `pkg/rungvx/run_flags.go`

Line 256, `--mount` usage string: `symlinks=virtual|contained` -> `symlinks=virtual|contained|host`.

### 4.10 Docs

- `docs/components/hostfs.md` lines 70-75: change `symlinks=virtual|contained` to `symlinks=virtual|contained|host`, and add a bullet after `SymlinkContained`:
  "**`SymlinkHost` (opt-in, Linux only)**: Shows every host symbolic link with its host target string, including absolute targets and relative targets that leave the mount. The Sentry resolves the target in the guest mount namespace; hostfs still opens every host path with `RESOLVE_NO_SYMLINKS` and never follows a link. Mount the target trees at the same guest paths. Renames keep absolute host links native and demote escaping relative links to `.gvx_meta`. Guest-created links follow `SymlinkContained`. Restore must use the same mode."
  In the rename bullet, note that in `SymlinkHost` mode directories holding absolute host links move without demotion.
- `docs/cli.md` line 140: keep the table row; if the file lists mount option values elsewhere, add `host` there. Add one example line under the mount section if one exists:
  `--mount type=bind,src=/projects,dst=/projects,readonly,symlinks=host`.
- `CHANGELOG.md`: upstream writes it at release time. Do not edit it on the feature branch; put the change text in the PR description.
- Docs must follow `AGENTS.md` writing rules: no em-dashes, plain English.

## 5. Security analysis

Threat model: an untrusted guest, a host tree mounted into it, and host processes that later read the same tree.

1. **No host-side resolution (source).** Section 2.1. The patch adds no host open, stat or walk. The link target string is data passed to the Sentry.
2. **Guest-side resolution is confined to the guest mount namespace (source).** `rp.HandleSymlink` (`vfs_lookup.go:140,172`) restarts resolution at the guest root for absolute targets. The guest reaches only what is mounted: other hostfs mounts (each pinned to its own host directory with its own `RESOLVE_BENEATH` root), the image rootfs, tmpfs. A target outside every mount resolves to the image rootfs or `ENOENT`. A relative target with `..` past the mount root climbs into the guest parent directory, as with a Linux bind mount. Tests T2 and the e2e check prove this with a host target that exists on the host but not in the guest.
3. **No guest-planted escaping host links.** Guest-created absolute or escaping links stay virtual (3.3). Guest renames never change the host-side meaning of a relative link: escaping relative links are demoted, contained ones keep the existing checks. Absolute links keep their host meaning at any path, so a native rename adds no new host-side reach.
4. **Pre-existing host links are trusted as data only.** Anyone who can write the host tree could already create such links for host processes. Exposing them to the guest lets the guest read the target string, which `ls -l` on the host also shows.
5. **TOCTOU.** A host process may retarget or replace a link at any time. hostfs re-reads it on revalidation (`refreshLocked`, cacheTTL) and the change of identity drops the dentry. Because the host never follows, a race can only change what the guest resolves inside its own namespace.
6. **Shared metadata.** Sandboxes that share one host directory must agree on the mode (existing check). Different sandboxes on different modes stay safe: a `virtual` sandbox still hides the links that a `host` sandbox shows. A `host` sandbox may rename an absolute host link natively, which a `virtual` peer then keeps hiding.
7. **Seccomp.** No new host system calls. The listing path makes fewer `readlinkat` calls in `host` mode.

## 6. Landlock and host lockdown

`hostlockdown.Apply` grants Landlock access to the realpaths of the configured mounts (`pkg/hostlockdown/lockdown_linux.go`, `applyLandlock(opts.Mounts)`) and the seccomp filter blocks `AT_FDCWD` opens. This patch opens no new host path, so the ruleset does not change.

A link from `/projects` into `/storage` works only if `/storage` is also mounted. That mount brings its own pinned root and Landlock rule. Without it, the guest resolves the path in its rootfs and gets `ENOENT`; the host process never gains access to `/storage`. This is the wanted property: link targets do not widen host access.

Automount note (inference, verify in e2e on the test host): when the guest walks into `/storage/<area>` through a link, hostfs reaches the autofs trigger with `statx(AT_NO_AUTOMOUNT)` and then opens it with `openat2`, which triggers the mount. The current measured result "automounts work" covers direct paths; confirm it also holds when the walk starts from a link.

## 7. Unit tests

All new hostfs tests use the existing `env` harness (`vfs_test.go:41`): `newEnvOpts`, `openEnvAt` (`volume_test.go:435`), `mountEnv`, `resolvedTempDir`, `e.host`, `e.readdir`, `e.direntTypes`, `e.lstat`, `e.stat`, `e.readlink`, `e.symlink`, `e.readFile`, `e.open`, `e.unlink`, `e.rename`, `e.renameFlags`, `e.mustMkdir`, `e.writeFile`, `wantErrno` (`vfs_test.go:271`), and `countingHost` / `newCountEnv` (`export_test.go:54,349`). Mirror the style of `TestHostSymlinksNeverTraversed` (`posix_test.go:479`) and `TestHostSymlinksStayHiddenWhileGuestSymlinksStayVirtual` (`vfs_extended_unix_test.go:44`). Both existing tests must keep passing unchanged: they are the regression guard for the default mode.

The guest root of `env` is the hostfs root. An absolute target `/gvxhl_real/shots` therefore resolves in the guest to `<workspace>/gvxhl_real/shots`, while on the host it points at a path that does not exist. This proves guest-side resolution with a single mount.

### 7.1 New file `pkg/sentry/fsimpl/hostfs/symlink_host_test.go` (no build tag)

- **T0 `TestHostSymlinkVisibleRule`**: table test of `(&Workspace{symlinkMode: m}).hostSymlinkVisible(rel, target)` for `m` in `SymlinkVirtual`, `SymlinkContained`, `SymlinkHost`. Cases: `("l", "a")`, `("d/l", "../c")`, `("d/l", "../../c")`, `("l", "/abs")`, `("l", "")`. Want true, true, false, false, false for virtual and contained; true, true, true, true, false for host. It builds a bare `Workspace`, so it runs on every OS.
- **T0b `TestParseSymlinkModeAcceptsHost`**: `parseSymlinkMode(SymlinkHost)` returns `SymlinkHost, nil`; `parseSymlinkMode("Host")` fails (values are case-sensitive at this layer; `pkg/gvx` lower-cases).

### 7.2 New file `pkg/sentry/fsimpl/hostfs/symlink_host_linux_test.go` (`//go:build linux`)

Helper:
```go
// openHostLinkEnv creates a workspace directory, lets setup populate it on the
// host, and mounts it in SymlinkHost mode. readOnly selects a read-only mount.
func openHostLinkEnv(t *testing.T, readOnly bool, setup func(dir string)) *env
```
Body: `dir := resolvedTempDir(t)`; `os.Chmod(dir, 0o755)`; `setup(dir)`; `ws, err := openWorkspace(dir, readOnly, workspaceOptions{coalesce: defaultCoalesceWindow, symlinkMode: SymlinkHost, noOrphanGC: true})`; `e := mountEnv(t, ws, dir)`; register a `t.Cleanup` that runs `e.root.DecRef(e.ctx)` and `ws.Close()` once (copy the `sync.Once` pattern of `openEnvAt`). Setup runs before open so read-only mounts get host content.

Shared fixture `linkFarm(t, dir)`: host `gvxhl_real/shots/f` = `"payload"`; `farm/` with `farm/abs -> /gvxhl_real/shots`, `farm/up -> ../../outside`, `farm/rel -> ../gvxhl_real/shots`; `file` = `"x"`. At the start of each test skip if `/gvxhl_real` exists on the host (`os.Lstat`), so the host-side dangling assumption holds.

- **T1 `TestSymlinkHostModeOpensOnLinux`**: `OpenWorkspaceWithOptions(dir, OpenOptions{SymlinkMode: SymlinkHost})` succeeds and `SymlinkMode()` returns `SymlinkHost`. On a single regular file it fails.
- **T2 `TestSymlinkHostExposesAbsoluteAndEscapingLinks`** (RW mount):
  - `e.readdir("farm")` is `[abs rel up]`; `e.direntTypes("farm")` gives `DT_LNK` for all three.
  - `e.readlink("farm/abs") == "/gvxhl_real/shots"`, `e.readlink("farm/up") == "../../outside"`.
  - `e.lstat("farm/abs")`: `Mode&S_IFMT == S_IFLNK`, `Mode&0o777 == 0o777`, `Size == len("/gvxhl_real/shots")`, `UID == 0`, `GID == 0`.
  - `e.readFile("farm/abs/f") == "payload"` and `e.stat("farm/abs")` is a directory (guest resolution).
  - `e.open("farm/up/x", O_RDONLY, 0)` fails with `ENOENT` (`..` clamps at the guest root).
  - Host escape check: create `outside := t.TempDir()` with `secret`; host link `hostabs -> outside` (absolute host path). `e.open("hostabs/secret", O_RDONLY, 0)` fails with `ENOENT`.
  - `O_NOFOLLOW`: `e.vfsObj.OpenAt(e.ctx, e.creds, e.fpop("farm/abs"), &vfs.OpenOptions{Flags: linux.O_RDONLY | linux.O_NOFOLLOW})` fails with `ELOOP`.
  - Host unchanged: `os.Readlink(e.host("farm/abs"))` still `/gvxhl_real/shots`; `e.ws.VirtualSymlinks()` is empty.
- **T3 `TestSymlinkHostReadOnlyMount`** (`readOnly=true`): listing and readlink as in T2; `e.unlink("farm/abs")`, `e.rename("farm/abs", "x")`, `e.symlink("new", "/a")` all fail with `EROFS`; `os.Lstat(e.host(MetaFileName))` reports not-exist after these calls.
- **T4 `TestSymlinkHostUnlinkAndLchown`**: `e.unlink("farm/abs")` succeeds; `os.Lstat(e.host("farm/abs"))` is not-exist; `e.readFile("gvxhl_real/shots/f")` still `"payload"`. Before the unlink, lchown `farm/rel` with `e.vfsObj.SetStatAt(..., e.pop("farm/rel"), &vfs.SetStatOptions{Stat: linux.Statx{Mask: linux.STATX_UID | linux.STATX_GID, UID: 1001, GID: 2002}})`; `e.lstat` shows `1001:2002`; host `os.Readlink` unchanged; `VirtualSymlinks()` still empty.
- **T5 `TestSymlinkHostRenameKeepsAbsoluteLinksNative`**:
  - `e.mustMkdir("other")`; `e.rename("farm/abs", "other/abs2")`; host `os.Readlink(e.host("other/abs2")) == "/gvxhl_real/shots"`; `farm/abs` gone on host; `VirtualSymlinks()` empty; `e.readFile("other/abs2/f") == "payload"`.
  - `e.rename("farm/up", "up2")`: host `os.Lstat(e.host("up2"))` and `os.Lstat(e.host("farm/up"))` are not-exist; `VirtualSymlinks()` contains `{up2, ../../outside}`; `e.readlink("up2") == "../../outside"`.
  - Recreate `farm/abs` and `farm/up` on the host. `e.rename("farm", "farm2")` succeeds (today it fails with `EACCES`); host `farm2/abs` is a native link with the same target; `farm2/up` is a virtual record; `farm2/rel` behaves as in `contained` (native or demoted per `hostSymlinkSafeAtLocked`; assert only that the guest `readlink` is unchanged).
  - Exchange: `e.renameFlags("other/abs2", "file", linux.RENAME_EXCHANGE)` succeeds; host `e.host("file")` is a link to `/gvxhl_real/shots`; host `e.host("other/abs2")` is a regular file with content `"x"`.
- **T6 `TestSymlinkHostGuestCreatedLinksFollowContained`**: `e.symlink("g_abs", "/gvxhl_real/shots")` is virtual (host `os.Lstat` not-exist, `VirtualSymlinks()` lists it, guest `readlink` correct, guest `readFile("g_abs/f")` works); `e.symlink("g_rel", "gvxhl_real/shots")` is native (`os.Readlink(e.host("g_rel")) == "gvxhl_real/shots"`); `e.symlink("g_up", "../x")` is virtual.
- **T7 `TestSymlinkHostRmdirSeesHostLinks`**: host `d/l -> /nowhere`; `e.vfsObj.RmdirAt(e.ctx, e.creds, e.pop("d"))` fails with `ENOTEMPTY`; host link still present.
- **T8 `TestSymlinkHostListingSkipsReadlink`** (only if step 4.2b keeps the skip): build an env like `newCountEnv` but with `symlinkMode: SymlinkHost` (copy `newCountEnv` into a local helper; do not change the shared one). Create 20 host links in `farm`, call `e.readdir("farm")` once to warm, `ch.reset()`, call `e.readdir("farm")` again after advancing the test clock past cacheTTL if the listing is cached, and assert `ch.calls["readlinkAt"] == 0` (read under `ch.mu`).
- **T9 `TestSymlinkHostShadowedByVirtualRecord`**: with the mount writable, guest `e.symlink("s", "/v")` first (virtual), then create a host link `s -> /h` with `os.Symlink`. Guest `readlink("s") == "/v"` and `readdir` lists `s` once.

### 7.3 New file `pkg/sentry/fsimpl/hostfs/symlink_host_other_test.go` (`//go:build !linux`)

- **T10 `TestSymlinkHostModeRefusedOffLinux`**: `OpenWorkspaceWithOptions(t.TempDir(), OpenOptions{SymlinkMode: SymlinkHost})` returns an error whose text contains `Linux`. This one runs on the macOS dev machine.

### 7.4 `pkg/gvx/hostfs_symlink_test.go` (extend existing tests, no new build tags)

- **`TestParseMountSymlinksOption`** (line 134): add `type=bind,src=<wsDir>,dst=/work,readonly,symlinks=host` and `symlinks=HOST`. On `runtime.GOOS == "linux"` expect success and `SymlinkMode == SymlinkHost` (lower-cased by `ParseMount`); elsewhere expect an error. Add `type=volume,src=v,dst=/v,driver=ext4lite,symlinks=host` to `badSpecs` (fails on every OS).
- **`TestMountSymlinkModeConfigValidation`** (line 33): add a case `Config{Mounts: []Mount{{Kind: MountBind, HostPath: wsDir, GuestPath: "/w", SymlinkMode: SymlinkHost}}}` and `Config{WorkspacePath: wsDir, WorkspaceSymlinkMode: SymlinkHost}`. They belong in `invalidConfigs` only when `runtime.GOOS != "linux"`; on Linux assert `cfg.normalize()` returns nil in a separate loop.
- **`TestOpenMountsSymlinkModeConflictValidation`** (line 98): on Linux add a pair `SymlinkHost` + `SymlinkContained` on one host dir and expect `ErrInvalidConfig`; and a matching RO/RW pair with `SymlinkHost` that opens and reports `hostfs.SymlinkHost` from `ws.SymlinkMode()`. Skip these sub-cases off Linux with `t.Skip` inside a `t.Run`.

### 7.5 `pkg/rungvx`

No logic change. Optional: in `run_flags_test.go`, extend an existing mount-flag test (for example `TestRunFlagsOverlayMount`, line 240, as a pattern) to parse `--mount type=bind,src=DIR,dst=/p,readonly,symlinks=host` and check `SymlinkMode` on Linux.

### 7.6 Running the tests

On the macOS dev machine (per `CLAUDE.md`):
- `go test ./pkg/sentry/fsimpl/hostfs -run 'SymlinkHost|HostSymlink'` runs T0, T0b, T10 and the existing default-mode tests.
- `go test ./pkg/gvx -run 'Symlink'` runs the non-Linux branches of 7.4.
- Compile the Linux-only tests without running them: `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c -o /dev/null ./pkg/sentry/fsimpl/hostfs ./pkg/gvx`, plus the `go build` and `go vet` commands in `CLAUDE.md`.

On the Linux test host: `go test ./pkg/sentry/fsimpl/hostfs ./pkg/gvx -run 'Symlink'`, then the full packages.

## 8. End-to-end check

### 8.1 Automated: new file `e2e/symlink_host_e2e_test.go`

Build tag `//go:build darwin || windows || linux`, as `e2e/symlink_contained_e2e_test.go`. `AGENTS.md` asks for OS-agnostic e2e tests, so the test branches on `runtime.GOOS`:
- Off Linux: `gvx.New` with a `SymlinkHost` mount returns an error wrapping `gvx.ErrInvalidConfig`. Stop there.
- On Linux: for each backend from `fixedAddressBackends()` (with `requireFixedAddressBackend` and `skipWhenFixedAddressRefused`, as the existing test does):
  - Host fixture: `storage := t.TempDir()` with `demo/shots/f` = `"payload"`; `projects := t.TempDir()` with `base/shots -> /storage/demo/shots` and `base/up -> ../../../storage/demo` (absolute guest paths; dangling on the host because the temp dirs are not at `/storage`).
  - Config: `Mounts: [{Kind: MountBind, HostPath: projects, GuestPath: "/projects", ReadOnly: true, SymlinkMode: gvx.SymlinkHost}, {Kind: MountBind, HostPath: storage, GuestPath: "/storage", ReadOnly: true}]`, `NetworkMode: gvx.NetModeNone`, `DisableHostLockdown: true` like the existing test. Add a second sub-run with host lockdown enabled if the existing e2e suite has a pattern for it; otherwise rely on 8.2.
  - Guest probe built like `buildE2EGuestSymlinkProbeELF` (separate builder function, same mechanics). It prints:
    `list=<sorted names of /projects/base>`, `readlink=<os.Readlink("/projects/base/shots")>`, `lmode=<lstat mode type is symlink>`, `read=<content of /projects/base/shots/f>`, `nofollow=<errno of open(O_NOFOLLOW) on the link>`, `up=<content of /projects/base/up/shots/f>`.
  - Expect `list=shots,up`, `readlink=/storage/demo/shots`, `lmode=symlink`, `read=payload`, `nofollow=ELOOP`, `up=payload`. After the run, host `os.Readlink` of both links is unchanged and `projects` holds no `.gvx_meta`.
  - Regression sub-run: same fixture with the `/projects` mount in default mode. Expect `list=` empty and `readlink` failing with `EACCES`. This pins the default behaviour.

### 8.2 Manual check on the test host

After `eval/build.sh` on `eval` with the feature branch merged, run the phase 2 gvx case with `--mount type=bind,src=$t,dst=$t,readonly,symlinks=host` in place of `-v $t:$t:ro` for each top-level tree (a follow-up edit to `eval/phase2-paths.sh` on `eval` only, never on the feature branch). Expected: `base_links` equals the host count; `readlink`, `follow_link` and `follow_stat` succeed; the environment bootstrap succeeds; automount of an unmounted area triggered through a link works. Keep `RSLAVE`/Docker cases as the reference. Label the results as measured with the commit printed in the header.

## 9. Patch size estimate

| Area | Files | Lines (approx.) |
|---|---|---|
| hostfs production | `symlink_rules.go`, `workspace_lookup.go`, `symlink_demote.go`, `workspace_mutate.go`, `rename_flags.go`, `hostfs.go`, `workspace_open.go` (comment only) | +55 / -12 |
| gvx and CLI | `pkg/gvx/mounts.go`, `pkg/gvx/config.go`, `pkg/rungvx/run_flags.go` | +30 / -6 |
| docs | `docs/components/hostfs.md`, `docs/cli.md` | +10 / -3 |
| unit tests | 3 new hostfs test files, `pkg/gvx/hostfs_symlink_test.go` | +350 to +450 |
| e2e | `e2e/symlink_host_e2e_test.go` | +150 |

About 100 production lines. One commit for code and unit tests, one for the e2e test is fine; a single commit also works for upstream.

## 10. Out of scope

- Real host owner/group reporting and mode passthrough (`hostfs-passthrough-writes`).
- `-v` option syntax and a `-workspace` CLI flag for symlink modes.
- `rungvx mount` live attach.
- macOS, Windows and Android support for `host` mode.
- Hard links of symbolic links.
- Keeping same-directory renames of escaping relative links native.

## 11. Open questions for the owner

1. **Guest-created links in `host` mode.** Spec: same as `contained`. Alternatives: (a) always virtual, as `virtual` mode; (b) also materialize absolute targets on the host. (b) lets the guest plant host links that host processes follow out of the mount; the spec rejects it unless the owner accepts that risk for read-write shared trees.
2. **Escaping relative links on rename.** Spec: demote to `.gvx_meta` (host loses the link). Alternative: keep them native when the parent directory does not change (host meaning unchanged). Small extra rule, extra tests.
3. **Mode name.** `host` may read as "the host resolves it". Alternatives: `verbatim`, `passthrough`, `guest`. Decide before the upstream PR.
4. **Listing without `readlinkat` (step 4.2b).** Keep for NFS link-farm listing cost, or drop for a smaller diff.
5. **Android.** It runs the same `hostOpenat` (with the `O_NOFOLLOW` fallback) and would be safe by the same argument. Spec refuses it to keep the test matrix small.
6. **macOS.** Its host layer also never follows (`openat` with `O_NOFOLLOW`, `hostfs.md` line 26). The requirement says Linux only; confirm upstream would not prefer Linux and macOS.
7. **`-v` ergonomics.** If users ask for it, a global flag such as `--hostfs-symlinks=host` that applies to every `-v` bind is cleaner than new `-v` syntax. Not in this patch.
8. **Default owner of exposed links.** `0:0`, as other unrecorded host files. Revisit with `hostfs-passthrough-writes`.
9. **`CLAUDE.md` finding text.** It names `classifyContainedTarget` as the cause. The gate is `validateSymlinkTarget` (section 2). Update the finding on `eval` when this lands.

## Owner decisions (2026-12-06)

- Mode name: `symlinks=host`.
- `metadata=host` (see hostfs-passthrough-writes.md) does not imply `symlinks=host`; both are set explicitly.
- Guest-created symlinks: with `symlinks=host` alone, follow the `contained` rules as specified here. When the mount also has `metadata=host`, create real host links verbatim (absolute ones included), as specified in hostfs-passthrough-writes.md.
- `-v` shorthand is not extended; `--mount` only for now.
- Linux only. Android and macOS stay refused.
- Order of work: this patch first, after the create-lookup mountstats measurement.
