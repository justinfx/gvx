# Spec: fewer host lookups on hostfs file create and unlink

Branch: `hostfs-create-lookup`, cut from the upstream tag `v0.31.10002026113000`, as `CLAUDE.md` requires for feature branches. Merge into `eval` afterwards.
Line numbers were read on `eval` at commit 8ec131e, where `pkg/sentry/fsimpl/hostfs` has no fork changes. Re-check them before editing.

Evidence labels used below:
- **source**: read in the gvx code at that commit.
- **kernel**: read in Linux NFS client source (links in section 12).
- **measured**: reported by the owner from the NFS benchmark.
- **inference**: reasoned from source, not yet run.

## 1. Goal and summary

Measured: creating 10,000 empty files on an NFSv3 mount costs 1.44-1.52x the host time inside gvx (host about 1.85 ms/file, gvx about 2.8 ms/file). Deletes cost 1.2-1.3x. The ratio is the same on systrap and KVM, so the cost is in hostfs.

Findings (details in sections 2-5):

1. A guest `open(O_CREAT)` of a new file makes **three** host lookups of names (source): one `statx` of the parent directory (revalidation, because the previous create invalidated it), one `statx` of the new name in the guest VFS walk, and one more `statx` of the same name in `createTargetLocked`. Then `openat(O_CREAT|O_EXCL)`, an `fstat` inside the backend open, and a second `statx` of the new descriptor.
2. The second lookup of the new name (`createTargetLocked` -> `locateLocked`) is redundant on Linux. **But it is probably not an NFS round trip on a default mount** (inference from kernel source): the guest-side lookup a few microseconds earlier left a negative dentry in the host kernel, and the NFS client trusts it while the directory is unchanged. Removing it alone saves one system call, not one RPC, unless the mount uses `lookupcache=positive` or `lookupcache=none`.
3. The real extra round trip is the **guest-side lookup itself** combined with `O_EXCL` (kernel). The host benchmark creates with `O_CREAT|O_WRONLY` (no `O_EXCL`): the NFS client sends LOOKUP + CREATE(UNCHECKED). hostfs always creates with `O_EXCL`: the NFS client sends CREATE(EXCLUSIVE) and then a SETATTR, and gvx's guest lookup adds a LOOKUP. That is 3 RPCs against 2, which matches the measured 1.5x.
4. The fix that removes a round trip is "create first": try the `O_EXCL` create before any lookup and fall back to today's path when the name exists. With no cached dentry and `O_EXCL`, the Linux NFS client skips the LOOKUP entirely (kernel). Result: CREATE + SETATTR, 2 RPCs, the same count as the host.
5. Unlink makes two `statx` calls of the same name (guest VFS lookup, then `unlinkLast` -> `lookupLocked`). The second one is redundant when the first was a host call in the same operation. It is probably cached in the host kernel on default mounts (inference), so the expected RPC saving for unlink is zero on a default mount. The unlink gap needs the measurement in section 9.1 before more work.

The patch has three parts:

- **Change A** (hostfs, `workspace_open.go`): optimistic `O_EXCL` create in `createFileLocked`. No pre-create `statx`. Fall back to today's code on any error that is not a plain "exists".
- **Change B** (Sentry VFS glue, `vfs_open.go`): create first in `openCreateAt` for an uncached name, with a per-directory hint so that opening existing files with `O_CREAT` does not pay an extra RPC.
- **Change U** (`vfs_lookup.go`, `vfs_mutate.go`, `workspace_mutate.go`): unlink reuses the entry the VFS lookup just read from the host.

All three are gated to volumes where hostfs keeps no name state: `!w.stateful && !w.needsExactCheck()`. That is every Linux host, and case-sensitive volumes elsewhere. Case-folding and Unicode-normalizing volumes keep today's path unchanged.

Two optional follow-ups (C, D) save one system call each and no RPC. They are described in section 7 and are not part of this patch.

## 2. Current create sequence, traced (source)

Guest call: `open(path, O_CREAT|O_WRONLY, 0644)` of a new name `n` in directory `p`, steady state (the directory pin is younger than `cacheTTL` = 1 s, `dirpin.go:37`). Linux host, case-sensitive volume, so `w.codec.active == false`, `w.stateful == false`, `needsExactCheck() == false`, `w.clutter` has no rules (`clutter.go:53-61`). `.gvx_meta` has no virtual symlinks (`w.meta.hasNames() == false`).

"Backend call" is the `hostBackend` method that `countingHost` counts (`export_test.go:52-338`). "Kernel call" is what the backend issues.

| # | Code location | Backend call | Kernel call(s) | NFSv3 on the wire (default `lookupcache=all`, default `ac`) |
|---|---|---|---|---|
| 1 | `vfs_open.go:29` `OpenAt` -> `maybeRefreshMeta(false)` (`metastore.go:738-754`) -> `readMetaLockSeqs` (`metastore.go:253`) | none (direct `ReadAt`) | `pread64` 16 bytes of `.gvx_meta.lock` | cached in page cache. One READ (and GETATTR) after each metadata flush, because the flush takes an `flock`, and the NFS client drops the file's cache when it takes a lock (inference). Amortized per flush, not per file. |
| 2 | `vfs_open.go:83` `walkParentDirLocked` -> `stepLocked` (`vfs_lookup.go:103`) -> `lookupChildLocked(root, "p")` (`vfs_lookup.go:36`). The dentry of `p` is stale, because the previous create ran `parent.inode.invalidateMeta()` (`vfs_open.go:165`). -> `Workspace.lookupIn` (`dirpin.go:347`) -> `maybeRefreshMeta` (same as #1) -> `acquirePin(".")` (root pin, no call) -> `locateIn` (`names.go:265`) | `lstatAt(root, "p")` | `statx(dirfd, "p", AT_SYMLINK_NOFOLLOW)` | normally attribute cache. GETATTR if the directory attributes are marked invalid or the mount uses `noac`/`actimeo=0`. |
| 3 | `vfs_open.go:94` `stepLocked(rp, parent)` -> `lookupChildLocked(p, "n")`: no child, no negative entry -> `lookupIn` (`dirpin.go:347`) -> `maybeRefreshMeta` (same as #1) -> `acquirePin("p")` (cached pin, no call) -> `virtualIn` (no call) -> `locateIn` -> `stat(leaf)` (`dirpin.go:367-369`). ENOENT; `mayHaveAlt` is false (`names.go:244-246`), so no listing. `negAdd("n")` at `vfs_lookup.go:56`. | `lstatAt(pin(p), "n")` | `statx(...)` -> ENOENT | **LOOKUP** (no dentry for a fresh name in the host kernel). |
| 4 | `vfs_open.go:105-106` -> `createChildForOpenLocked` (`vfs_open.go:141`): MayWrite check, `CheckBeginWrite`, `newOwner` (no host calls) -> `Workspace.createHandle` (`handle_open.go:56`) -> `createFileLocked` (`workspace_open.go:172`) -> `checkWritableLocked`, `checkMetaRoom` (no calls) -> `createTargetLocked` (`workspace_open.go:66`) -> `virtualAtLocked` (no call when the table has no links, `meta_keys.go:103-106`) -> `locateLocked` (`dirpin.go:440`) -> `acquirePin("p")` (cached) -> `locateIn` | `lstatAt(pin(p), "n")` | `statx(...)` -> ENOENT | **normally none** (kernel): the host kernel holds a negative dentry from #3, and the parent directory has not changed since, so `nfs_neg_need_reval` trusts it. **LOOKUP** on `lookupcache=positive` or `lookupcache=none` mounts. |
| 5 | `createTargetLocked` returns `hostChild(hostDir, p.create), p.create` (`workspace_open.go:98-103`); `hostPath` makes no host call (`names.go:192-194`) | none | none | none |
| 6 | `createFileLocked` `parentPinLocked` (`workspace_open.go:186`, cached) -> `openChildAt(pin, leaf, O_RDWR|O_CREATE|O_EXCL, 0600)` (`workspace_open.go:191`) -> `openIn` (`inode_unix.go:263`) | `openChildAt` | `openat(dirfd, "n", O_RDWR|O_CREAT|O_EXCL|O_NOFOLLOW|O_CLOEXEC|O_NONBLOCK, 0600)` | **CREATE (EXCLUSIVE)** then **SETATTR** (kernel: `nfs3_proc_create` sets the real attributes after an exclusive create). The negative dentry from #3 is trusted for a create, so no LOOKUP here. |
| 7 | `openIn` (`inode_unix.go:274-277`) | (inside `openChildAt`) | `fstat(fd)` | attribute cache (attributes came back with SETATTR) |
| 8 | `openIn` (`inode_unix.go:287`) | (inside `openChildAt`) | `fcntl(F_SETFL)` to clear `O_NONBLOCK` | none |
| 9 | `createFileLocked` `w.host.fstat(f)` (`workspace_open.go:195`) -> `hostRoot.fstat` (`inode_unix.go:359`) | `fstat` | `statx(fd, "", AT_EMPTY_PATH, BASIC|BTIME)` | attribute cache |
| 10 | `keyOf` (`meta_keys.go:68`): NFSv3 reports no birth time, so `fidOK` is false (`inode_linux.go:75`) and the key is a path key -> `putRec` (`meta_keys.go:317`) -> `meta.put` marks dirty and wakes the flusher (`meta_table.go:98`) | none | none now; see #13 | none now |
| 11 | `setAlt` (returns at once, `names.go:108`), `addDirNameLocked` -> `updateDirName` (`workspace_lookup.go:147`): `watchNoteName` (in memory, returns when no host watch is active, `watcher.go:384-388`), `inos.dropDir` (in memory), then returns because `tracksDirNames()` is false (`workspace_lookup.go:150-152`) | none | none | none. On stateful or exact-check hosts this step costs `holdPin` + `fstatDir` (one host call). |
| 12 | `handle_open.go:63` `wrapLocked` (in memory); `vfs_open.go:164-168` `negDel`, `invalidateMeta(parent)`, `attachChildLocked`; `d.open` -> `openRegular` with the created handle (`regular_file.go:103-142`, no host call); `IN_CREATE` notify (in memory) | none | none | none |
| 13 | Background, once per `defaultCoalesceWindow` = 250 ms (`hostfs.go:63`): `flushLoop` -> `flushMeta` (`metastore.go:457`) -> `flock(LOCK_EX)`, `pread` lock header, `statx(.gvx_meta)`, `pwrite` journal frame, `fsync`, `fstat`, `pwrite` lock header, `flock(LOCK_UN)` | `lstatAt` on the meta host, others direct | as listed | NLM LOCK/UNLOCK (unless `local_lock=flock`), WRITE + COMMIT, possibly GETATTR. About 8 RPCs per 250 ms, shared by every create in that window (about 90 files at 2.8 ms each). Under 0.1 RPC per file (inference). |
| 14 | Guest `close` -> `regularFD.Release` -> handle `decRef` -> `close(fd)` | none | `close` | none for an empty file |

Totals per create on a default NFSv3 mount (inference from the table):
- Host system calls issued by hostfs: 9 (3 `statx` by name, `openat`, `fstat`, `fcntl`, `statx` by fd, `pread`x2 or more, `close`). The bench test counts these as 5 backend calls, which equals the current steady budget in `hostcalls_test.go:24`.
- NFS RPCs: LOOKUP + CREATE + SETATTR = **3**, plus about 0.1 amortized flush RPCs.

Host baseline for the same Python loop (`eval/phase5-nfs-perf.sh:48`, `os.open(..., O_CREAT|O_WRONLY, 0o644)`; kernel): no cached dentry and no `O_EXCL`, so `nfs_lookup` sends a LOOKUP; then `nfs_create` sends CREATE(UNCHECKED), which needs no SETATTR. **2 RPCs.**

### 2.1 Did the VFS already do a negative lookup? (source)

Yes. Step #3 is a host `statx` of the same leaf through the same pinned directory handle, under the same `fs.mu` hold, a few microseconds before step #4. Step #3 runs under `w.mu.RLock` and releases it. Step #4 runs under `w.mu.Lock` (`handle_open.go:57`). When the guest already had a negative entry younger than `cacheTTL` (`negHit`, `vfs_lookup.go:43`), step #3 makes no host call, but step #4 still does.

Could step #4 reuse step #3's result? It could, by threading a token through `createHandle`. This spec does not do that, because the `O_EXCL` create already is the authoritative existence check. Threading a token would keep the guest lookup (the real round trip) and only remove the cached one. Change A removes step #4 without any token, and Change B removes step #3.

## 3. Current unlink sequence, traced (source)

Guest call: `unlink("p/n")`, steady state as in the benchmark: the dentry of `n` exists from the earlier stat loop but its metadata is older than `cacheTTL`; the dentry of `p` was invalidated by the previous unlink (`vfs_mutate.go:486`).

| # | Code location | Backend call | Kernel call | NFSv3 on the wire (default mount) |
|---|---|---|---|---|
| 1 | `UnlinkAt` (`vfs_mutate.go:436`) -> `walkParentDirLocked` (`vfs_mutate.go:439`) -> `lookupChildLocked(root, "p")` -> `lookupIn` -> `maybeRefreshMeta` (`pread`) | `lstatAt(root, "p")` | `statx` | normally attribute cache |
| 2 | `vfs_mutate.go:451` `lookupChildLocked(p, "n")`: dentry stale -> `lookupIn` -> `maybeRefreshMeta` (`pread`) -> `locateIn` -> `stat(leaf)`; `checkPin` (no call); `entryFromInfoAt` (no call for a regular file, `workspace_lookup.go:337-342`) | `lstatAt(pin(p), "n")` | `statx` | The dentry's verifier no longer matches the directory, which changed with every REMOVE. The client revalidates it, usually with a LOOKUP (kernel, inference about the exact branch). The host's own `unlink` pays the same revalidation, so this is not a gvx-only cost. |
| 3 | `vfs_mutate.go:476` `fs.ws.unlinkLast(rel)` (`workspace_mutate.go:559`) -> `maybeRefreshMeta(false)` (`pread`) -> `w.mu.Lock` -> `checkWritableLocked` -> `lookupLocked` (`workspace_lookup.go:272`) -> `lookupProbeLocked` (`workspace_lookup.go:279`) -> `virtualAtLocked` (no call) -> `locateLocked` -> `lstatAt` | `lstatAt(pin(p), "n")` | `statx` | normally none: #2 just revalidated the dentry. LOOKUP on `lookupcache=none`. |
| 4 | `unlinkHostLocked` (`workspace_mutate.go:732`) -> `parentPinLocked` (cached) -> `unlinkAt` | `unlinkAt` | `unlinkat(dirfd, "n", 0)` | **REMOVE** |
| 5 | `handles.detach`, `removeDirNameLocked` (returns early, as create #11), `dropAlt` (returns at once), `meta.del(e.key)` (path key; marks dirty) | none | none | flush as create #13 |
| 6 | `vfs_mutate.go:481-492`: `noteUnlinked`, `invalidateMeta` x2, `negAdd`, notify, `detachLocked` | none | none | none |

Totals per unlink: 3 `statx` by name + `unlinkat` + about 3 `pread` of the lock header. RPCs: LOOKUP (revalidation) + REMOVE, the same as the host's own unlink, plus possible GETATTRs (inference). The 1.2-1.3x unlink gap is therefore not explained by a known extra RPC. Section 9.1 measures it.

## 4. Kernel facts the design relies on

All from the Linux NFS client source (links in section 12). The owner's kernel version should be checked against these, but the logic has been stable for many years.

- `nfs3_proc_create`: with `O_EXCL`, `createmode = NFS3_CREATE_EXCLUSIVE`. After an exclusive create the client calls `nfs3_proc_setattr` to set the real attributes ("When we created the file with exclusive semantics, make sure we set the attributes afterwards"). Without `O_EXCL`, `createmode = NFS3_CREATE_UNCHECKED` and no SETATTR.
- `nfs_lookup`: "If we're doing an exclusive create, optimize away the lookup but don't hash the dentry." With `O_EXCL` and no cached dentry, no LOOKUP is sent.
- `nfs_neg_need_reval`: "Don't revalidate a negative dentry if we're creating a new file." For a non-create lookup, a negative dentry is trusted while the directory's change attribute matches the one stored in the dentry, unless the mount has `lookupcache=positive|none` (`NFS_MOUNT_LOOKUP_CACHE_NONEG`).

Consequence: once gvx stops looking the name up before an `O_EXCL` create, the host kernel never looks it up either.

## 5. What cannot be removed

- The `O_EXCL` on the host create stays. It is how hostfs proves the guest created the file (owner-only host mode 0600, a fresh `.gvx_meta` record, clutter replacement). A non-exclusive create cannot tell a new file from one a host process created a moment earlier. So the SETATTR that NFSv3 adds to every exclusive create stays. After this patch gvx sends CREATE + SETATTR where the host sends LOOKUP + CREATE. The counts match, but SETATTR is a metadata write on the server and LOOKUP is a read, so a small residual gap is expected (inference). Section 9.2 calibrates it with an `O_EXCL` host run.
- The `.gvx_meta` record for the new file stays: the guest mode (0644) and owner differ from the host's (0600, sentry uid).

## 6. Design

### 6.1 Gate

Add one method on `Workspace` (new, in `workspace_open.go` next to `createTargetLocked`):

`func (w *Workspace) plainNames() bool` returns `!w.stateful && !w.needsExactCheck()`.

When it is true, `locateIn` (`names.go:265-298`) reduces to: `leaf := hostLeaf(parent, name)`; `stat(leaf)`; found -> `foundProbe` (hidden or clutter classification); ENOENT -> `{create: leaf}`; any other error -> that error. It never lists the directory, never sets `collided`, and `hostLeaf` is a pure function of the name (`names.go:178-188`: identity, or `codec.leafForm` for the Windows-name rules on a case-sensitive volume). Changes A and B rely on exactly this.

### 6.2 Change A: optimistic exclusive create in `createFileLocked`

New sequence of `createFileLocked(rel, perm, uid, gid)` (`workspace_open.go:172-208`):

1. `checkWritableLocked(rel)` (unchanged, line 173).
2. `rel == "."` -> `errIsDir` (unchanged, line 176).
3. `checkMetaRoom(recKey{})` (unchanged, line 179). It must stay before the first host change.
4. **New.** If `w.plainNames()`:
   1. If `_, r := w.virtualAtLocked(rel); r != nil` -> return `fs.ErrExist`. (Same check as `createTargetLocked` line 67. No host call while the table has no links.)
   2. `parent, name := splitParent(rel)`; `leaf, err := w.hostLeaf(parent, name)`; on error return it (same error `locateIn` would return first).
   3. `pin, err := w.parentPinLocked(rel)`; on error return it. (Today the same error surfaces from line 186 after `locateLocked` treats a missing directory as a missing entry.)
   4. `f, err := w.host.openChildAt(pin.h, leaf, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)`.
   5. On success: keep `pin` held and go to step 6 (the shared tail).
   6. On error: release `pin`. Then:
      - If `errors.Is(err, fs.ErrExist)` and `!w.clutter.candidate(leaf)`: return `fs.ErrExist`. The name holds an entry that is not clutter, which is exactly when `createTargetLocked` returns `fs.ErrExist` today (line 75-76). `syscall.Errno(EEXIST)` satisfies `errors.Is(err, fs.ErrExist)`; return the plain `fs.ErrExist` anyway, so callers see the same value as before.
      - Otherwise (any other error, or `EEXIST` on a name that may be clutter): fall through to the slow path below. The slow path re-classifies with a `statx` and produces today's exact result. This matters on NFS: with `O_EXCL` the kernel skips the lookup and may report `EACCES` or `EROFS` (from the directory permission check) for a name that exists. Today's code would have returned `fs.ErrExist` for it, and `OpenFile`, `WriteFile` and the VFS rely on that to fall back to opening the existing file.
5. **Slow path** (today's code, unchanged): lines 182-194: `createTargetLocked`, `parentPinLocked`, `openChildAt(O_EXCL)`.
6. **Shared tail** (today's lines 195-207, unchanged): `fstat`, unlink-on-fstat-failure, `putRec`, `setAlt`, `addDirNameLocked`, return. Keep `defer w.releasePin(pin)` semantics: the pin must be held through the `unlinkAt` in the fstat failure branch.

Restructure suggestion for a weaker implementer: extract today's lines 195-207 into `func (w *Workspace) finishCreateLocked(rel, leaf string, pin *dirPin, f *os.File, perm, uid, gid uint32) (*os.File, entry, error)`. Call it from the fast path and from the slow path. The caller keeps ownership of `pin` and releases it after `finishCreateLocked` returns.

Do not change `createTargetLocked`. `mkdir` (`workspace_open.go:299`) and `symlink` (`workspace_open.go:495`) keep using it. Extending the optimistic pattern to `mkdirAt` is possible later but is out of scope.

Semantics preserved by A (source):
- Existing visible entry (file, directory, symlink, hidden-by-name internal file): host `EEXIST` -> `fs.ErrExist`, as `createTargetLocked` line 74-76.
- Existing clutter (`.DS_Store`, AppleDouble `._x`, `Thumbs.db` under the matching host rules): `clutter.candidate(leaf)` is true -> slow path -> `createTargetLocked` unlinks the clutter and creates, as today (lines 74-91). On Linux `clutterRulesFor("linux")` has no rules (`clutter.go:60`), so this branch never runs there, but tests run darwin rules on Linux (`clutter_test.go:28-36`).
- Virtual symlink at the name: step 4.1 returns `fs.ErrExist`.
- Reserved metadata names: `checkWritableLocked` rejects them first (unchanged).
- Read-only workspace, closed workspace, single-file workspace: `checkWritableLocked` (unchanged).
- Meta table full: `checkMetaRoom` before any host change (unchanged).
- Race with a host process that creates the name: `O_EXCL` decides, then `EEXIST` -> `fs.ErrExist`. Today a create between `locateLocked` and `openChildAt` already ends the same way.
- Race with a host process that removes the parent directory: `openat` on the pinned handle of a removed directory returns `ENOENT` -> slow path -> same error as today.
- Errno mapping: `fs.ErrExist` -> `EEXIST` through `translateHostError`/`hostErrno` (`inode_unix.go:598-610`); other errors come from the slow path, so they are today's.

Cost on success: one backend call fewer (`lstatAt`). On a default NFS mount this is one system call, normally not an RPC (section 2, row 4). On `lookupcache=positive|none` it is one LOOKUP.

### 6.3 Change B: create first in `openCreateAt`

This removes the guest-side lookup (section 2, row 3), which is the LOOKUP RPC.

New field on `inode` (`vfs.go`, next to `negChildren` at lines 293-295):

`createFirst bool `state:"nosave"``. Comment: set on a directory inode when the last `O_CREAT` open in it created a new file; cleared when a create-first attempt found the name taken. Protected by `fs.mu`. `nosave` fields are not listed in `hostfs_state_autogen.go`, so that file needs no change (source: `negChildren` is absent from it).

New helper in `vfs_open.go`, extracted from `createChildForOpenLocked` (lines 141-169):

`func (fs *filesystem) createChildLocked(rp *vfs.ResolvingPath, parent *dentry, name string, mode linux.FileMode) (*dentry, *hostHandle, error)`

It does lines 142-154 and 161-168 of today's function: the `.`/`..` check, `parent.inode.checkPermissions(MayWrite)`, `CheckBeginWrite`/`EndWrite`, `newOwner`, `fs.ws.createHandle`, and on success `negDel`, `invalidateMeta(parent)`, `attachChildLocked`, `IncRef`. On failure it returns the **untranslated** error from `createHandle`, or the Linux errno from the permission or mount checks. It also sets `parent.inode.createFirst = true` on success.

`createChildForOpenLocked` keeps its signature and behavior: it calls `createChildLocked`, then applies today's `ErrExist` retry rule (lines 155-160) and `translateHostError` (line 162).

Change to `openCreateAt` (`vfs_open.go:52-139`). Inside the `for` loop, after `name := rp.Component()` (line 93) and before `stepLocked` (line 94), insert the create-first attempt. Conditions, all required:

1. `fs.ws.plainNames()` (section 6.1).
2. `!fs.ws.ReadOnly()` (`hostfs.go:774`). On a read-only workspace an `O_CREAT` open of an existing file must still open it.
3. `name != "." && name != ".."` and `len(name) <= maxFilenameLen`. (`stepLocked` handles these today; keep that.)
4. `parent.children[name] == nil`. A cached dentry may be a symlink to follow, a mount point, or an existing file; all go through today's path. A mount point always has a dentry in `children`, so no mount can hide behind a missing dentry.
5. `mustCreate || parent.inode.createFirst`.
6. `parent.inode.checkPermissions(rp.Credentials(), vfs.MayWrite) == nil`. Without write permission an `O_CREAT` open of an existing file must still succeed, so skip the attempt instead of failing.
7. `!retriedExist` (the attempt runs at most once per `openCreateAt`).

When all hold, call `createChildLocked(rp, parent, name, opts.Mode)`:

- **Success**: run today's success tail, lines 115-123 (`defer createdChild.DecRef`, `unlock`, `createdChild.open(..., createdHandle)`, `fd.SetCreated()`, `IN_CREATE` notify). Factor lines 115-123 into a small closure or helper so both call sites share it.
- **`errors.Is(err, iofs.ErrExist)`**: set `parent.inode.createFirst = false`; `parent.inode.negDel(name)` (a stale negative entry would otherwise send the normal path straight back to create); if `mustCreate` return `linuxerr.EEXIST`; otherwise fall through to today's `stepLocked` path for this iteration. Mark the attempt done so the loop does not repeat it (use the existing `retriedExist` flag or a new local `triedCreateFirst`; a new local is clearer).
- **Errors from the permission or mount checks inside `createChildLocked`** (`EACCES` from `checkPermissions`, `EROFS` or other from `CheckBeginWrite`): fall through to today's path. Condition 6 makes `EACCES` unlikely here, but `CheckBeginWrite` can still fail on a read-only mount. Distinguish them by returning them from `createChildLocked` wrapped in a package-private sentinel (`errCreatePrecondition`), or by doing the two checks in `openCreateAt` before calling the helper. Either is fine; the second avoids a sentinel. If the checks move, `CheckBeginWrite`/`EndWrite` must still bracket `createHandle`.
- **Any other error**: return `translateHostError(err)`. It is authoritative: Change A already ran today's slow path for every error other than a plain "exists", and the slow path only reaches `openChildAt` when `locateLocked` saw the name missing.

The hint makes the cost bounded:
- New-file workloads (untar, copy, the benchmark): the first create in a directory takes today's path and sets the hint. Every later create skips the lookup.
- Existing-file workloads (`open(O_CREAT|O_TRUNC)` over files that exist, log appends): while the hint is false, nothing changes. A switch from "creating" to "opening existing" costs one failed CREATE(EXCLUSIVE), which is one RPC, once, then the hint is false again.
- Guest `O_EXCL` (`mustCreate`) always tries first when no dentry is cached. Today that costs one LOOKUP (found) and returns `EEXIST`. Create first costs one failed CREATE and returns `EEXIST`. Same count.

Semantics preserved by B (inference from source):
- `O_EXCL` on any existing name (file, directory, host symlink, virtual symlink, hidden internal file): `EEXIST`. Linux `open(O_CREAT|O_EXCL)` returns `EEXIST` for a dangling symlink too, which today's line 95-98 also does.
- `O_CREAT` without `O_EXCL` on an existing name: `ErrExist` -> today's path, which follows symlinks (lines 95-104), opens files, and returns `EISDIR` for directories (`dentry.open` line 203-205).
- Trailing slash (`rp.MustBeDir()`): returns `EISDIR` at line 90-92, before the attempt. Unchanged.
- `O_TMPFILE`: handled before `openCreateAt` (line 30-32). Unchanged.
- Permission ordering: MayExec on the parent is checked at line 87 before the attempt; MayWrite is checked by condition 6. Unchanged results.
- Mount write counting: `CheckBeginWrite`/`EndWrite` bracket `createHandle` exactly as today.
- inotify: same `IN_CREATE` notify on success; the host watcher sees the same `watchNoteName` from `addDirNameLocked`.
- `fd.SetCreated()`: only on a real create, as today.

### 6.4 Change U: unlink reuses a fresh VFS entry

New function in `vfs_lookup.go`:

`func (fs *filesystem) lookupChildCheckedLocked(parent *dentry, name string) (*dentry, *entry, error)`

Body: today's `lookupChildLocked` (lines 36-69). Return `&e` as the second result when `fs.ws.lookupIn` ran and succeeded in this call (both the "child matches, `commitMeta`" branch at lines 61-64 and the attach branch at line 68). Return `nil` when the result came from cache (lines 39-45) or on error. `lookupChildLocked` becomes a wrapper that drops the second result. No other caller changes.

In `UnlinkAt` (`vfs_mutate.go:436-494`):
- Line 451: call `lookupChildCheckedLocked`; keep `hostEntry`.
- Line 476: if `hostEntry != nil && !hostEntry.virtual` and `fs.ws.plainNames()`, call `fs.ws.unlinkLastKnown(child.relPath, *hostEntry)`. Otherwise call `fs.ws.unlinkLast(child.relPath)` as today.

In `workspace_mutate.go`:
- Extract today's lines 573-596 (from `if !e.virtual {` to the end of `unlinkLast`) into `func (w *Workspace) unlinkEntryLocked(rel string, e entry) (bool, error)`. `unlinkLast` becomes: lines 560-572 unchanged, then `return w.unlinkEntryLocked(rel, e)`.
- New `func (w *Workspace) unlinkLastKnown(rel string, e entry) (bool, error)`:
  1. `w.maybeRefreshMeta(false)`; `w.mu.Lock()`; `defer w.mu.Unlock()`.
  2. `checkWritableLocked(rel)`; `rel == "."` -> `errIsDir` (as lines 563-568).
  3. If `_, r := w.virtualAtLocked(rel); r != nil`: a peer sandbox's `.gvx_meta` commit added a virtual link at the name since the VFS lookup. Redo `e, err = w.lookupLocked(rel)` (today's path).
  4. Otherwise recompute `e.key = w.keyOf(rel, e.info)` (pure function, `meta_keys.go:68`; guards against a key-mode change between the two calls).
  5. `e.isDir()` -> `errIsDir`.
  6. `return w.unlinkEntryLocked(rel, e)`.

Why only when the VFS lookup was a host call in the same `UnlinkAt`: then the entry is as fresh as the one `lookupLocked` would read. The two reads are microseconds apart, both after `fs.mu` was taken, and no guest operation on this mount can run in between. A host process can still change the name between the read and `unlinkat`; today's code has the same window between its `statx` and `unlinkat`. When the VFS served the child from cache, keep today's call: a destructive operation should not act on data up to `cacheTTL` old.

`last` (`e.info.nlink <= 1`) and the record key come from the same `statx` that today's code would use, so hard-link accounting and `.gvx_meta` deletion are unchanged.

Cost: one `statx` fewer per unlink when the child was stale. On a default NFS mount this is a cached revalidation, not an RPC (inference). On `lookupcache=none` it saves one LOOKUP.

## 7. Optional follow-ups (not in this patch)

- **C. Drop the second fstat on create.** `openIn` already calls `fstat` (`inode_unix.go:274`) and `createFileLocked` calls `w.host.fstat` again (`workspace_open.go:195`). Returning `hostInfo` from the backend open (a new `createChildAt(dir, name, perm) (*os.File, hostInfo, error)` on `hostBackend`, with Linux using `statx` with `statxMask` in place of `unix.Fstat`) would save one system call per create. It touches the backend interface, `countingHost`, and the darwin and Windows backends. No RPC saving.
- **D. Do not force a parent revalidation after every create and unlink.** `vfs_open.go:165` and `vfs_mutate.go:486` call `parent.inode.invalidateMeta()`, so the next path walk through the parent `statx`es it (section 2, row 2). A walk needs only identity and mode, which `identityFresh` (`vfs.go:351`) already models. Marking only times stale (`markDataChanged`, `vfs.go:359`) and letting intermediate walk steps accept `identityFresh` would save one system call per create and per unlink. It changes the consistency contract of `lookupChildLocked`, so it needs its own review. No RPC saving on a default mount.

## 8. Edge cases checklist

| Case | Expected result (same before and after) | Covered by |
|---|---|---|
| New name, plain Linux volume | created, guest mode from `open`, record in `.gvx_meta` | 10.2 T1, budgets |
| Name exists as a regular file, `O_CREAT|O_EXCL` | `EEXIST`, host file untouched | T3 |
| Name exists, `O_CREAT` only, created by a host process behind the guest | opens existing, content kept, no new record, host default mode shown | T2 |
| Name exists, `O_CREAT|O_TRUNC` | opens and truncates existing | T2 variant |
| Name is a directory | `O_CREAT` -> `EISDIR`; `O_CREAT|O_EXCL` -> `EEXIST` | T5 |
| Name is a virtual symlink (`.gvx_meta`) | `O_EXCL` -> `EEXIST`; `O_CREAT` -> follows link and creates or opens the target | T4 |
| Name is a host symlink (contained mode) | `O_EXCL` -> `EEXIST`; `O_CREAT` -> today's follow behavior | T4 variant |
| Name is a host clutter file, darwin rules | create replaces the clutter; guest sees the new file with the guest mode | T6 |
| Name is a hostfs internal name (`ephemeralTmpPrefix` + x) present on host | `EEXIST` | T7 |
| Name is `.gvx_meta` | `EPERM` | existing tests |
| Guest lacks write permission on parent, name exists | opens existing | T8 |
| Guest lacks write permission on parent, name missing | `EACCES` | T8, existing `TestPermissionChecksUseVirtualMode` |
| Host reports `EACCES` for an exclusive create of an existing name (NFS behavior) | opens existing (`O_CREAT`), `EEXIST` (`O_EXCL`) | T9 (fault hook) |
| Read-only workspace | existing opens; missing -> `EROFS` | T10 |
| Negative entry then host creates the name | `O_CREAT` opens the host file | T11, existing `TestCreationIsVisibleAfterNegativeEntry` |
| Case-folding or Unicode-normalizing volume | unchanged path (gate false) | existing names/codec tests |
| Unlink of a stale child | one name `statx`, file removed, record deleted | U1 |
| Unlink of a fresh child | unchanged (two calls as today) | U2 |
| Unlink of one of two hard links | other name keeps content; `last == false` | U3 |
| Unlink of a virtual symlink | unchanged path | existing symlink tests |

## 9. Measurement and benchmark

### 9.1 Phase 0: count RPCs before changing code

The RPC model in sections 2-3 is inference. Confirm it first. Per-op RPC counters for each NFS mount are in `/proc/self/mountstats` (section "per-op statistics": one line per op, first number is the op count). gvx's host calls go through the same host NFS client, so a host-side snapshot captures them.

Procedure, on the test host, for each runtime (host, gvx):
1. Make an empty test directory on the NFS mount, for example `/nfs/scratch/rpc-test`.
2. Save `/proc/self/mountstats`.
3. Run only the create loop for N = 10,000 (the `meta` mode of `eval/phase5-nfs-perf.sh`'s `bench.py`, or a copy that stops after `meta_create`).
4. Save `/proc/self/mountstats` again. Diff the counts of `LOOKUP`, `CREATE`, `SETATTR`, `GETATTR`, `ACCESS`, `REMOVE`, `WRITE`, `COMMIT`, `LOCK`/`UNLOCK` (NLM counters may be elsewhere) for the mount that holds the test directory. Divide by N.
5. Repeat for the unlink loop.

Expected per file (inference):

| Run | LOOKUP | CREATE | SETATTR | Other |
|---|---|---|---|---|
| host, `O_CREAT|O_WRONLY` | 1 | 1 | 0 | ~0 |
| host, `O_CREAT|O_EXCL|O_WRONLY` | 0 | 1 | 1 | ~0 |
| gvx today | 1 | 1 | 1 | <0.1 (flush) |
| gvx with A only | 1 | 1 | 1 | same |
| gvx with A+B | 0 | 1 | 1 | same |

If gvx today shows 2 LOOKUPs per file, the mount uses `lookupcache=positive|none` (check `findmnt` options) and Change A alone saves one RPC. If the unlink diff shows more RPCs per file for gvx than for the host, record which op; that decides whether follow-up D or something else is needed.

### 9.2 End-to-end benchmark

Run `eval/phase5-nfs-perf.sh` as today (it reports `meta_create` and `meta_unlink` in ms for host, docker, gvx). Add one variant to `bench.py` for calibration: a `meta_create_excl` loop with `os.O_CREAT | os.O_EXCL | os.O_WRONLY` on a fresh directory. The host's `meta_create_excl` is the floor gvx can reach while hostfs uses `O_EXCL` on NFSv3.

Expected (inference, assuming the time is dominated by RPCs): gvx `meta_create` drops from about 2.8 ms/file toward the host's `meta_create_excl` figure, roughly 1.9-2.1 ms/file. Unlink: little change from Change U on a default mount.

### 9.3 In-process benchmark on NFS (no sandbox needed)

`TestHostfsBench` (`bench_test.go:197`) runs the bench cases through `newEnv`, which uses `t.TempDir()`. `t.TempDir()` honors `TMPDIR`. So:

`TMPDIR=/nfs/scratch HOSTFS_BENCH=1 go test ./pkg/sentry/fsimpl/hostfs/ -run 'TestHostfsBench$' -v`

reports ns/op and the backend call counts of "create small file at depth 5" on the NFS mount, before and after the patch. Combine with 9.1's mountstats diff around the command for RPCs per op.

## 10. Unit tests

All new tests go in `pkg/sentry/fsimpl/hostfs`. Write the semantic tests (10.2 T2-T11, 10.3 U2-U3) first and run them on the **unpatched** code. They must pass there. Then apply the patch and run them again. The call-count tests (T1, U1, budget changes) are expected to fail before the patch.

Run: `go test ./pkg/sentry/fsimpl/hostfs/ -run 'Create|Unlink|Budget|Clutter|Negative|Permission' -count=1`, then the whole package.

### 10.1 Test helper changes (`export_test.go`)

`countingHost` exists and wraps the real backend (`export_test.go:52-338`), created by `newCountEnv` (`export_test.go:349`). Add, test-only:

1. **Per-name counts.** In `countingHost.lstatAt` and `countingHost.openChildAt`, also count `"lstatAt:"+name` and `"openChildAt:"+name` through `c.count`. `got`, `Got`, `dump` work unchanged. `syscalls()` must not double-count them: skip keys that contain `':'` in the loop at `export_test.go:104-108`, and in `total()` at lines 139-143.
2. **Fault hook.** Add a field `openChildAtHook func(name string, flags int) error`. In `countingHost.openChildAt`, if the hook is set and returns non-nil, count the call and return `(nil, hookErr)` without calling the wrapped backend.
3. **Env with clutter rules and counting.** Add `newCountEnvOpts(t, opts workspaceOptions) (*env, *countingHost, *testClock)`: same as `newCountEnv` but starting from the given options (set `clock` and `wrapHost` on top). `newCountEnv` calls it with `workspaceOptions{coalesce: defaultCoalesceWindow}`.

### 10.2 Create tests (new file `create_first_test.go`, package `hostfs`)

Use package-internal tests (`package hostfs`) so the helpers above are reachable without new exports. Every test uses `newCountEnv` unless stated. Paths are relative to the mount root.

- **T1 `TestCreateMakesNoNameLookupWhenHintIsSet`**: `mustMkdir("d")`. Create `d/a` with `O_CREAT|O_WRONLY` (normal path, sets the hint). `ch.reset()`. Create `d/b`. Assert `got("lstatAt:b") == 0`, `got("openChildAt:b") == 1`, `got("fstat") == 1`. Then assert `mustStat("d/b").Mode & 0o7777 == 0o644` and the host file `e.host("d/b")` exists with mode 0600.
- **T1b `TestFirstCreateInDirectoryLooksUpOnce`**: fresh `d`; `ch.reset()`; create `d/a`. Assert `got("lstatAt:a") == 1` (was 2 before Change A).
- **T2 `TestCreateFirstOpensExistingHostFile`**: create `d/a` (hint on). Write `d/b` on the host with `os.WriteFile(e.host("d/b"), []byte("host"), 0o600)`. `ch.reset()`. Open `d/b` with `O_CREAT|O_WRONLY`, mode 0o644; must succeed; close. Assert `e.readFile("d/b") == "host"`, mode reported equals host default (0o600), `got("openChildAt:b") == 2`, `got("lstatAt:b") == 1`. Then create `d/c`: assert `got("lstatAt:c") == 1` (hint was cleared). Then create `d/e`: `got("lstatAt:e") == 0` (hint set again). Variant T2t: same with `O_CREAT|O_WRONLY|O_TRUNC`; content becomes empty.
- **T3 `TestCreateExclusiveOnHostFileReportsExist`**: host-write `d/x`. Open `d/x` with `O_CREAT|O_EXCL|O_WRONLY`: `wantErrno(..., linuxerr.EEXIST)`. Host content unchanged. With A+B: `got("lstatAt:x") == 0`, `got("openChildAt:x") == 1`.
- **T4 `TestCreateThroughVirtualSymlink`**: default symlink mode is virtual. `e.symlink("d/link", "target")` (check helper argument order in `vfs_test.go`). Set the hint by creating `d/a`. `O_CREAT|O_EXCL` on `d/link` -> `EEXIST`. `O_CREAT|O_WRONLY` on `d/link` -> success; host has `d/target`, host has no `d/link` entry. Variant T4h for a host symlink: create one on the host with `os.Symlink("target2", e.host("d/hl"))`; assert today's result for `O_EXCL` (`EEXIST`) and record today's result for `O_CREAT` in the test (run on unpatched code first and assert that value).
- **T5 `TestCreateOnHostDirectory`**: host `os.Mkdir(e.host("d/sub"), 0o700)` (no guest lookup). Hint on. `O_CREAT|O_WRONLY` -> `EISDIR`; `O_CREAT|O_EXCL` -> `EEXIST`.
- **T6 `TestCreateReplacesHostClutter`**: `newCountEnvOpts(t, workspaceOptions{coalesce: defaultCoalesceWindow, hostOS: hostOSDarwin})`. Host-write `.DS_Store` with "finder", and `._k` with `appleDouble(120)` (helper in `clutter_test.go:39`). Guest `O_CREAT|O_EXCL|O_WRONLY` mode 0o644 on each: success. Host files are now empty; guest `stat` shows mode 0o644; `readdir(".")` lists both names. Run with the hint off and on (create `a` first for the second run, in a subdirectory).
- **T7 `TestCreateOnHiddenInternalNameReportsExist`**: host-write `ephemeralTmpPrefix + "x"` in `d`. Guest `O_CREAT|O_EXCL` on that name -> `EEXIST` (today's result: `createTargetLocked` finds it hidden, not clutter). Confirm on unpatched code first.
- **T8 `TestCreateFirstRespectsGuestPermissions`**: pattern from `posix_test.go:656-669`. As root: `mustMkdir("locked")`, create `locked/a` and `locked/f` (sets hint), set `locked/f` mode 0o666, set `locked` mode 0o555. As user 1000: `O_CREAT|O_WRONLY` on `locked/f` -> success; on `locked/new` -> `EACCES`.
- **T9 `TestCreateFallsBackWhenHostDeniesExclusiveCreate`**: host-write `d/f` with "keep". Hint on. Set `ch.openChildAtHook` to return `unix.EACCES` (wrapped like the backend does, `fmt.Errorf("hostfs: open %q: %w", name, unix.EACCES)`) when `flags&os.O_EXCL != 0 && name == "f"`. Guest `O_CREAT|O_WRONLY` on `d/f` -> success, content "keep". Guest `O_CREAT|O_EXCL` on `d/f` -> `EEXIST`. Guest `O_CREAT` on a missing `d/g` with the hook also denying `g` -> `EACCES`.
- **T10 `TestCreateOnReadOnlyWorkspace`**: pattern from `vfs_extended_test.go:2471-2480` (`OpenWorkspace(dir, true)` + `mountEnv`). Pre-create host `f`. `O_CREAT|O_RDONLY` on `f` -> success. `O_CREAT|O_RDONLY` on `missing` -> `EROFS`.
- **T11 `TestCreateAfterNegativeEntryOpensHostFile`**: `stat("d/r")` -> `ENOENT`. Host-write `d/r` "h". Guest `O_CREAT|O_WRONLY` on `d/r` -> success; content "h". Do it once with the hint off and once with it on.
- **T12 `TestWorkspaceCreateFileFastPath`** (Workspace API): `ws.OpenFile("x", os.O_CREATE|os.O_WRONLY, 0o644)` twice: second call opens the existing file (exercises `OpenFile` line 128 with `fs.ErrExist` from the fast path). `ws.WriteFile("x", data, 0o600)` on the existing file: content replaced, mode 0o600 (exercises `WriteFile` line 219).

### 10.3 Unlink tests (same new file or `unlink_known_test.go`)

- **U1 `TestUnlinkOfStaleChildLooksUpOnce`**: `newCountEnv`; create `d/u`; `mustStat("d/u")`; `clock.advance(cacheTTL)`; `mustStat("d")` (re-warms the parent pin and dentry so only the child is stale); `ch.reset()`; `e.unlink("d/u")`. Assert `got("lstatAt:u") == 1` (2 before), `got("unlinkAt") == 1`, host file gone, `stat("d/u")` -> `ENOENT`.
- **U2 `TestUnlinkOfFreshChildKeepsWorkspaceLookup`**: create `d/u`; `mustStat("d/u")`; `ch.reset()`; unlink. Assert `got("lstatAt:u") == 1` (the VFS made no host call; `unlinkLast` still reads the host). Documents the conservative rule.
- **U3 `TestUnlinkOneOfTwoHardLinks`**: write `d/a` "x"; `e.link("d/a", "d/b")`; advance the clock past `cacheTTL`; unlink `d/a`; `readFile("d/b") == "x"`; `stat("d/b").Nlink == 1`; the `.gvx_meta` record of `d/b` still applies (set mode 0o640 on `d/a` before the unlink and check `d/b` reports 0o640 after).

### 10.4 Budget updates (`hostcalls_test.go`)

- `syscallBudget["create small file at depth 5"]`: 5 -> **3** (removes the `createTargetLocked` `lstatAt` and the guest lookup `lstatAt`; the remaining calls are the parent revalidation `lstatAt`, `openChildAt`, `fstat`). Note: `syscalls()` must ignore the new per-name keys (10.1 item 1).
- `firstTouchBudget["create small file at depth 5"]`: 6 -> **5** (the first create still takes the lookup path, Change A removes one call).
- Run `TestOperationsStayWithinHostCallBudget` and `TestFirstRunStaysWithinHostCallBudget`. If the measured value is lower than the new budget, lower the budget to the measured value and note why in the commit message. If it is higher, the patch is wrong; do not raise the budget.
- `TestMutationCostDoesNotGrowWithDepth` must still pass unchanged.

### 10.5 Existing tests that must keep passing

Whole package, in particular: `cache_test.go` (`TestCreationIsVisibleAfterNegativeEntry` line 122, `TestUnlinkAndRecreateStayConsistent` line 164, `TestMissingNameCostsOneHostCallThenNone` line 100), `clutter_test.go`, `posix_test.go`, `vfs_extended_test.go`, `names_test.go`, `codec_test.go`, `symlink_contained_test.go`, `watcher_test.go`, `save_restore_test.go`, `metastore_multiprocess_test.go`. On a macOS machine, also `vfs_extended_darwin_test.go` (the gate keeps case-insensitive APFS on today's path).

## 11. Files touched (summary)

| File | Change |
|---|---|
| `pkg/sentry/fsimpl/hostfs/workspace_open.go` | `plainNames()`; fast path and `finishCreateLocked` in `createFileLocked` |
| `pkg/sentry/fsimpl/hostfs/vfs.go` | `inode.createFirst` field (`nosave`) |
| `pkg/sentry/fsimpl/hostfs/vfs_open.go` | `createChildLocked` helper; create-first attempt in `openCreateAt`; shared success tail |
| `pkg/sentry/fsimpl/hostfs/vfs_lookup.go` | `lookupChildCheckedLocked`; `lookupChildLocked` wraps it |
| `pkg/sentry/fsimpl/hostfs/vfs_mutate.go` | `UnlinkAt` uses the checked lookup and `unlinkLastKnown` |
| `pkg/sentry/fsimpl/hostfs/workspace_mutate.go` | `unlinkEntryLocked` extracted; `unlinkLastKnown` |
| `pkg/sentry/fsimpl/hostfs/export_test.go` | per-name counts, `openChildAtHook`, `newCountEnvOpts` |
| `pkg/sentry/fsimpl/hostfs/hostcalls_test.go` | budgets |
| `pkg/sentry/fsimpl/hostfs/create_first_test.go` (new) | tests 10.2 and 10.3 |
| `docs/components/hostfs.md` | one paragraph: creates on plain-name volumes try an exclusive create first; the per-directory hint; unlink reuses a fresh lookup |
| `eval/phase5-nfs-perf.sh` | optional `meta_create_excl` variant (9.2) |

Expected size: about 150 lines of non-test code, 350 lines of tests.

## 12. References

- `nfs3_proc_create`, exclusive create and post-create SETATTR: https://grok.openbmc.org/xref/openbmc/linux/fs/nfs/nfs3proc.c?r=25763b3c
- `nfs_lookup` skips the lookup for an exclusive create (discussion quoting the code): https://lore.kernel.org/linux-fsdevel/YGJ1UyTYumVZCa8v@zeniv-ca.linux.org.uk/T/
- Same optimization, original patch: https://coral.googlesource.com/linux-mtk/+/fd6840714d9cf6e93f1d42b904860a94df316b85%5E%21/fs/nfs/dir.c
- `nfs_neg_need_reval`, no revalidation of a negative dentry for a create: https://github.molgen.mpg.de/git-mirror/linux/commit/1d976af17be6d2a26e26acc8bd501ce1fcabe3a2
- `lookupcache=` options (`NFS_MOUNT_LOOKUP_CACHE_NONEG`): https://git.linaro.org/plugins/gitiles/kernel/linux-linaro-stable.git/+/4eec952e42314b53e48fef1f54dd89cbf9789734%5E%21/fs/nfs/dir.c

## 13. Open questions for the owner

1. NFS mount options of the test mount (`findmnt -T <dir> -o OPTIONS`): is `lookupcache` default? Is `local_lock` set? `actimeo`/`noac`? The expected savings in sections 2-3 assume defaults.
2. Does the 9.1 mountstats diff confirm 3 RPCs per gvx create and 2 per host create? If gvx shows extra GETATTRs, follow-up D moves up.
3. Is the residual SETATTR cost acceptable? Removing it needs a non-exclusive create, which this spec rejects for correctness (section 5).
4. Should Change B's hint also start true for a directory the guest itself just created with `mkdir`? That would make even the first file in a fresh directory skip the lookup. It is safe (a create-first miss only costs one failed CREATE) and small, but it was left out to keep the patch minimal.
5. Should Change A be extended to `mkdir` (`workspace_open.go:287-326`) in the same patch? Its pre-create `statx` is the same pattern, and `mkdirAt` returns `EEXIST` atomically.

## Owner decisions (2026-12-06)

- Test host NFS mount options (measured): NFSv3, `sec=sys`, `hard`, `noacl`, `local_lock=none`, default `lookupcache` and attribute caching (no `noac`, no `actimeo`).
- First step: the `/proc/self/mountstats` per-operation measurement (host create vs gvx create) to confirm the 2 vs 3 RPC model before code changes.
- Keep `O_EXCL`; the residual SETATTR is accepted.
- `mkdir` optimisation and the post-`mkdir` create-first flag: out of scope for this patch.
- Order of work: after hostfs-absolute-symlinks.

## Revision after measurement (2026-12-06)

Measured on the test host (KVM, NFSv3, default mount):

- `/proc/self/mountstats` (phase5c): host create is LOOKUP + CREATE (2 RPCs). gvx create is LOOKUP + CREATE + SETATTR + GETATTR (4), not the 3 that section 2 predicted. gvx unlink is REMOVE plus 0.07 to 0.21 GETATTR and 0 to 0.32 LOOKUP.
- strace (phase5d), host system calls per guest create: `statx` 3.0, `fstat` 1.0, `fcntl` 3.0, `openat2` 1.0. Per unlink: `statx` 2.95 to 3.9.
- `hostBackend` calls (`TestProfileHostCallsPerOp`, both metadata modes): create 5 (`lstatAt` 3, `openChildAt` 1, `fstat` 1); unlink 4 (`lstatAt` 3, `unlinkAt` 1). Stacks confirm rows 2, 3 and 4 of section 2 and rows 1 to 3 of section 3.

Changes to scope:

- Follow-ups C (drop the second `fstat` on create) and D (no forced parent revalidation after create and unlink) move into this patch. The extra GETATTR per create is the likely cost of the post-create `statx` by descriptor after SETATTR invalidated the cached attributes (inference); C removes that call.
- Order of commits: D, U, C, A, B. Each commit adds a `countingHost` assertion for its saving, so a regression shows in unit tests.
- Targets (backend calls per op, steady state): create 5 to 2 (`openChildAt`, plus `lstatAt` only when the create-first hint is off); unlink 4 to 2 (`lstatAt` of the name, `unlinkAt`).
- Verification: phase5d (system calls), phase5c (RPCs), then phase5 with `NFILES=2000 REPS=1` for a quick check and the full run at the end.
