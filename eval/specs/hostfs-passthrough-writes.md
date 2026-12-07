# Spec: hostfs `metadata=host` mode (passthrough writes for bind mounts)

Branch: `hostfs-passthrough-writes`, cut from the upstream tag `v0.31.10002026113000`. Merge into `eval` after review. Follow the repo rules in `CLAUDE.md` (owner-authored commits, no attribution lines, no site names, ask before push).

Evidence labels used below, as `CLAUDE.md` asks:
- **measured**: observed on the test host (from the findings in `CLAUDE.md`).
- **source**: read in the code at the tag, with file and line.
- **inference**: reasoning, not yet checked by a test.

Line numbers are from the tag. Re-check them before editing; nearby patches may shift them.

---

## 1. Goal

Add an opt-in, Linux-only mode for directory bind mounts in which a guest write behaves like a write by the real host user:

1. New files and directories get the guest-requested mode minus the guest umask, not 0600/0700.
2. `chmod` changes the host file.
3. `chgrp` changes the host group when the host kernel allows it (the host process is a member of the group). `chown` to another uid fails with `EPERM`. A no-op `chown` succeeds.
4. `stat` reports the real host uid, gid and mode, mapped to guest ids as identity. Sentry permission checks then use real ownership.
5. No `.gvx_meta` file, lock file or journal is created, read or written for these mounts. The only residual metadata is an in-memory table for sockets and FIFOs (section 3.9). Guest `symlink(2)` creates a real host symlink.
6. Timestamps and `user.*` xattrs go to the host. Other xattr namespaces are refused.

The default (no option, or `metadata=virtual`) must not change in any way. Non-Linux hosts reject the option with a clear error.

Name of the option: **`metadata=host`** (values `virtual`, the default, and `host`). Rationale:
- It says what changes: where file metadata (mode, owner, group, symlinks) lives. Today it lives in `.gvx_meta` ("virtual"); in this mode it lives on the host.
- `owners=host` undersells it: modes, symlinks and the journal change too.
- `virtual` matches the existing `symlinks=virtual` vocabulary, and `host` matches the sibling patch's `symlinks=host` (see `eval/specs/hostfs-absolute-symlinks.md`).

---

## 2. Current behaviour, traced

### 2.1 Measured (test host, `CLAUDE.md`)

- Guest-created host files are 0600 and directories 0700, whatever the guest asked for.
- Guest chmod/chown/chgrp succeed and never change the host file.
- Host files without a `.gvx_meta` record appear as `root:root` with host mode bits, so a non-root guest is denied on group-owned paths that the real user can reach.
- setgid directory group inheritance works on the host (the host kernel does it).

### 2.2 Source

| What | Where |
|---|---|
| Regular file create, fixed 0600 | `pkg/sentry/fsimpl/hostfs/workspace_open.go:191` in `createFileLocked` (172-208). Guest mode/uid/gid go to `putRec` at 201-203. |
| Directory create, fixed 0700 | `inode_unix.go:390-397` `mkdirIn`; called by `mkdirAt` (381). Guest attr recorded at `workspace_open.go:321` in `mkdir` (287-326). |
| Special node placeholders, 0600 | `special_node.go:142` in `mknodLocked` (125-156); record at 151. Whiteout = char 0:0 via `createWhiteoutLocked` (162). |
| `O_TMPFILE`, 0600 | `tmpfile.go:131` and `tmpfile_linux.go:39` in `createTmp` (95-158); `linkTmp` (183) records attr at 216. |
| chmod/chown only touch the record | `workspace_open.go:337-424` (`Chmod`, `Chown`, `setAttr`, `propagateLinkAttrLocked`). |
| Attribute source | `workspace_lookup.go:213-247` `effectiveAttr`: record wins; without one, `UID=0, GID=0, Mode=host perm`. Symlinks: `effectiveSymlinkAttr` 311-324. |
| hostInfo has no uid/gid | `host.go:171-194`; filled by `statxToHostInfo` in `inode_linux.go:69-93`. |
| Sentry DAC check | `vfs.go:462-465` `inode.checkPermissions` -> `vfs.GenericCheckPermissions(creds, ats, mode, nil /*ACL*/, uid, gid)`. |
| SetStat path | `vfs_stat.go:52-75` `setStat` -> `vfs.CheckSetStat` (54), `applyTruncateStat`, `applyModeAndOwnerStat` (94-118, handles `ClearPrivs` at 107), `applyTimestampStat` (120-144, converts `UTIME_NOW` to an explicit time via `statxTime`), `dentry.setAttr` (154-178). |
| New-file owner | `vfs_mutate.go:30-36` `newOwner` (fsuid, setgid parent group). `MkdirAt` 127-139 adds `S_ISGID` when inherited. |
| Guest umask | Applied by the Sentry syscall layer before hostfs: `pkg/sentry/syscalls/linux/sys_file.go:78` (open/creat), `:215` (mknod), `:1069` (mkdir). Symlinks take no umask. hostfs receives the masked mode. |
| `.gvx_meta` lifecycle | `hostfs.go:728-748` (`openMetaLock`, `loadMeta`, `sweepEphemeral`, `flushLoop`, `startOrphanGC`). Single-file mode skips all of it at 721-727 and keeps a memory-only table. |
| Single-file guards (the model for "memory-only metadata") | `metastore.go:276, 315, 458, 494, 510, 529, 739`; `orphans.go:175, 521`; `save_restore.go:211, 285, 458, 537`. |
| Rename demotes host symlinks into `.gvx_meta` | `workspace_mutate.go:142-341` (`renameHostEntryLocked`: symlink case 240-263, dir case 265-319 via `scanDirHostSymlinksLocked` and `demoteCandidatesInPlaceLocked`); `rename_flags.go:158-342` (`exchangeLocked`). |
| Contained symlink creation | `workspace_open.go:479-576` (`symlink`, `materializeSymlinkLocked`), gated by `canMaterializeSymlinkLocked` (`symlink_rules.go:442`). |
| Host symlink visibility | `workspace_lookup.go:360` `validateSymlinkTarget` (`workspace_open.go:578`). Owned by the sibling patch. |
| xattrs | `xattr.go:32-56` (two stores), `xattrSet` 251-277 (falls back to the meta store on `EPERM`/`EOPNOTSUPP`), `xattr_linux.go:69-107` `withXattrFD` (opens regular files `O_RDONLY`). |
| ACLs | `vfs_stat.go:290-305`: `GetPosixACLAt` returns none, `SetPosixACLAt` returns `EOPNOTSUPP`. |
| Mount options | `pkg/gvx/mounts.go`: `SymlinkMode` 71-102, `Mount` 107-183, `ParseVolume` 231-259, `ParseMount` 313-535, `validateBindSource` 992-1007, `mountList` 1194-1206, `validateHostMountPlacements` 1291-1408, `openMountsWithMode` 1410-1630 (hostfs open at 1595-1625). Config: `config.go:426-429` `WorkspaceSymlinkMode`, `:474-477` `User`, `:400-402` `Warnings`. |
| Guest credentials | `pkg/gvx/identity.go:35-60` `guestUser` (Config.User, else image user, else root); `control_exec.go:~85-134` `resolveExecCredentials` for `exec -u`; `user.go` `execUser`. Called from `kernel_runner.go:425`. |
| CLI | `pkg/rungvx/run_flags.go:256` `--mount` help, `:274-276` `-u/--user`, `:341/348` `ParseVolume`/`ParseMount`, `:558` `User:`. `exec.go:72` `-u` for exec. |
| Seccomp | `pkg/gvx/syscallfilter_linux.go:175-231` (embedder rules for host dirs); `runsc/boot/filter/config/config_main.go:406-566` (`hostFilesystemFilters`). With `HostFSReadWrite` the filter already allows `fchmod(fd, any)` (499-502), `fchownat(fd, any path, any, any, AT_EMPTY_PATH|AT_SYMLINK_NOFOLLOW)` (492-498), `mkdirat(fd, any, any mode)` (532-536), `symlinkat` (553-557), `fgetxattr`/`fsetxattr` (465-486). `fchmodat` is allowed only on `procSelfFD`, which gvx sets to `MaxUint32` (`syscallfilter_linux.go:57-58`), so it is effectively denied. |
| Landlock | `pkg/hostlockdown/landlock_linux.go:32-66`: RW mounts get `MAKE_*` and `TRUNCATE`. Landlock has no access right for chmod, chown, utimes or setxattr (inference from the Landlock ABI; no rule in the file names one). |

---

## 3. Design

### 3.1 New option and state

hostfs:
```go
// MetadataMode selects where hostfs keeps POSIX metadata of a directory workspace.
type MetadataMode string

const (
    MetadataVirtual MetadataMode = "virtual" // default: .gvx_meta journal
    MetadataHost    MetadataMode = "host"    // host file system, Linux only
)
```
- `OpenOptions.Metadata MetadataMode` (empty = virtual).
- `workspaceOptions.metadata MetadataMode`.
- `Workspace.hostMeta bool`, set in `initWorkspace`, never changes after it returns.
- `func (w *Workspace) HostMetadata() bool` (exported accessor, for pkg/gvx and restore).
- `func (w *Workspace) volatileMeta() bool { return w.single != "" || w.hostMeta }` (unexported; "the metadata table lives in memory only").
- `parseMetadataMode(MetadataMode) (MetadataMode, error)`, placed next to `parseSymlinkMode` in `symlink_rules.go` or in the new `hostmeta.go`.

`openWorkspace` (`hostfs.go:522`) and `initWorkspace` (`hostfs.go:564`) reject, with errors whose text contains the option name:
- `MetadataHost` when `runtime.GOOS != "linux"`: `hostfs: Metadata "host" is supported on Linux hosts only`. Android (`GOOS=android`) is excluded too.
- `MetadataHost` with a single-file workspace (`single != ""`): unsupported in v1 (open question 6).
- `MetadataHost` with a non-empty `metaDir`: `MetaDir has no use with Metadata "host"`.
- `MetadataHost` with a non-empty `symlinkMode`: rejected in v1, except `SymlinkHost` once the sibling patch lands (section 3.8).
- `opts.caps != nil` stays allowed (tests).

### 3.2 Workspace lifecycle in host mode

In `initWorkspace` (`hostfs.go:564-750`), add after the single-file early return (721-727):
```go
if w.hostMeta {
    // Metadata lives on the host. No .gvx_meta, no lock file, no journal,
    // no flush loop, no orphan collector.
    if !readOnly && !opts.restoreMode {
        w.sweepEphemeral() // still removes stale ~gvx~tmp.* files
    }
    committed = true
    return w, nil
}
```
Consequences:
- `openMetaLock` and `loadMeta` never run. `.gvx_meta.lock` is never created. An existing `.gvx_meta` from an earlier default-mode run is ignored, not read, not changed.
- `w.meta` stays an empty `metaTable` that only sockets and FIFOs use (3.9).
- `.gvx_meta*` names stay reserved and hidden (`isReservedPath`, clutter rules). Reason: a default-mode sandbox may share the directory; the guest of a host-mode sandbox must not be able to corrupt its journal. Cost: the guest cannot create a file named `.gvx_meta`.
- The capability probe (`platformCaps`, `caps.go:76` `.gvx-probe-*` file, created and removed at once) still runs on writable mounts. It is not metadata. Unchanged.

Guards to change from "single" to "volatile" (each line verified at the tag):

| File:line | Function | Change |
|---|---|---|
| `metastore.go:276` | `openMetaLock` | `if w.volatileMeta() { return nil }` (defensive; not reached) |
| `metastore.go:315` | `tryOpenMetaLockReadOnlyLocked` | `w.volatileMeta()` |
| `metastore.go:458` | `flushMeta` | `w.readOnly \|\| w.volatileMeta()` |
| `metastore.go:494` | `withMetaExclusiveLocked` | `!w.readOnly && !w.volatileMeta() && lf == nil` -> `os.ErrClosed`. **Without this every rename and link fails with `os.ErrClosed` in host mode.** |
| `metastore.go:510` | `syncMetaIfChangedLocked` | `w.volatileMeta()` |
| `metastore.go:529` | `flushMetaLocked` | `w.readOnly \|\| w.volatileMeta()` |
| `metastore.go:739` | `maybeRefreshMeta` | `w.volatileMeta()` |
| `metastore.go:~760` | `refreshMetaSlow` | add `if w.volatileMeta() { return }` at the top (defensive) |
| `orphans.go:175` | `orphanStep` | `w.volatileMeta()` (collector is not started anyway) |

Guards that must **not** change (host mode still has ephemeral files):
- `orphans.go:521` `sweepUnclaimedEphemeral`: keep `w.single != ""` only.
- `save_restore.go:211` `stageUnlinkedBacking` and `:285` `removeEphemeral`: keep `w.single != ""` only.
- `save_restore.go:458` and `:537`: single-file specific; see section 3.12 for the host-mode additions.

### 3.3 Host uid/gid in `hostInfo`

`host.go:171-194`: add two fields after `perm`:
```go
// uid and gid are the host owner and group. Only Linux fills them. hostfs
// reports them in host metadata mode.
uid uint32
gid uint32
```
- `inode_linux.go:69-93` `statxToHostInfo`: `uid: st.Uid, gid: st.Gid`. The mask `STATX_BASIC_STATS` already includes `STATX_UID|STATX_GID`.
- Check that every Linux stat path goes through `statxToHostInfo`: `lstatatInfo`, `fstatInfo`, `statxInfo` (`inode_linux.go:49-67`), and `hostRoot.fstat`/`lstat` (`inode_unix.go:325-370`). If any path builds `hostInfo` from `unix.Stat_t`, fill `uid`/`gid` there too.
- macOS and Windows leave them zero. No behaviour change there because host mode is Linux-only.
- `hostInfo` is `+stateify savable`. Regenerate `hostfs_state_autogen.go` with `./scripts/gostateify.sh` on the dev machine (needs Go) and verify with `./scripts/gostateify.sh -check`. Checkpoint images taken before the patch may not load after it (inference; same as any savable struct change). Note it in the commit message.

This commit alone changes no behaviour (the fields are unused in default mode).

### 3.4 Attributes reported in host mode

`workspace_lookup.go:213` `effectiveAttr`: add at the top:
```go
if w.hostMeta {
    return w.hostAttr(rel, info)
}
```
New `hostAttr` (in new file `hostmeta.go`, no build tag):
```go
// hostAttr is the attribute of a host entry in host metadata mode: the host
// mode, owner and group. A record exists only for a socket or FIFO
// placeholder and gives the file type and nothing else.
func (w *Workspace) hostAttr(rel string, info hostInfo) POSIXAttr {
    typ := uint32(linux.S_IFREG)
    if info.kind == hostKindDir {
        typ = linux.S_IFDIR
    }
    a := POSIXAttr{Mode: typ | info.perm&0o7777, UID: info.uid, GID: info.gid}
    if info.kind == hostKindRegular && info.size == 0 && w.meta.len() > 0 {
        if r := w.meta.get(w.keyOf(rel, info)); r != nil {
            if st := placeholderType(info, r.attr); st != 0 {
                a.Mode = st | info.perm&0o7777
            }
        }
    }
    return a
}
```
- Use `w.meta.get` directly, not `recOf`/`recOfGone`: those call `adopt` (`meta_keys.go:186`), which scans directories for orphan records. Nothing to adopt in host mode.
- `metaTable` has no `len()` at the tag (`meta_table.go` has `hasPathRecs` 291 and `memBytes` 338); add a cheap `len()` under its leaf lock; the guard only avoids a key computation for the common case of an empty table.
- `Mtime`/`Ctime` stay zero, so `statxFor` (`vfs_stat.go:230-279`) reports host times.
- `dirTimes` is not consulted (no virtual symlinks exist in host mode).

`workspace_lookup.go:311` `effectiveSymlinkAttr`: in host mode return `POSIXAttr{Mode: S_IFLNK|0o777, Symlink: target, UID: info.uid, GID: info.gid}` and skip the record lookup.

Identity mapping: hostfs reports host ids as `KUID`/`KGID` values unchanged. The Sentry root user namespace maps them 1:1 (source: `identity.go:59` builds credentials in `root.UserNamespace`). A guest child user namespace shows unmapped ids as the overflow id, as Linux does.

Effect on the Sentry checks: `inode.checkPermissions` (`vfs.go:462`), `CheckSetStat` (`vfs_stat.go:54`), `mayDelete`/sticky (`vfs_mutate.go:155-161`), `MayLink` (`vfs_mutate.go:112`) and `newOwner`'s setgid test (`vfs_mutate.go:30-36`) all see real host owner, group and mode. No code change in those functions.

### 3.5 Guest credentials in this mode

Decision:
- **Default unchanged**: the guest runs as `Config.User`, else the image user, else root. Reason: images that need root (package installs into the rootfs) keep working, and the option does not silently change the process identity.
- **New opt-in host identity**: `rungvx --user=host` and SDK `Config.HostIdentity bool`. The guest runs as the host process's effective uid, effective gid, and full supplementary group list.
- **Warning**: when any mount has `metadata=host` and the resolved guest uid is neither 0 nor the host euid, pkg/gvx writes one line to `Config.Warnings`: `gvx: mount %s uses metadata=host but the guest runs as uid %d; files owned by uid %d will be treated as another user's. Use --user=host.`

Why `--user=host` is the recommended setting (inference, checked by the e2e matrix):
- Guest root passes every Sentry DAC check (`CAP_DAC_OVERRIDE`), and the host kernel then decides. That works but reports confusing ownership: every file shows uid `<host uid>`, not 0, so tools that compare owners with the caller fail. Example: git refuses a repository owned by another uid ("dubious ownership") unless `safe.directory` is set.
- Guest = host identity makes the Sentry check and the host check agree, including group access via the ~300 supplementary groups (measured count in `CLAUDE.md`).
- Any other guest uid is treated as "other" for the host user's files: the Sentry denies access that the host would grant (double denial). The warning covers this.

Implementation (pkg/gvx):
- `Config.HostIdentity bool` in `config.go` next to `User` (474-477). Doc: "HostIdentity runs the guest as the effective uid, effective gid and supplementary groups of the host process. It excludes User. Linux only."
- Validation in `Config.normalizeWithMode` (`config.go:645`): `HostIdentity && User != ""` -> `ErrInvalidConfig`; `HostIdentity && runtime.GOOS != "linux"` -> `ErrInvalidConfig`.
- Capture before lockdown, in `New` before `openMounts` (find the call site that also calls `openMounts`): `s.hostIdent = hostIdentity{uid: uint32(os.Geteuid()), gid: uint32(os.Getegid()), groups: os.Getgroups()}`. Store it on `Sandbox` (not savable state; restore captures it again in its own `New`). Do this only when `cfg.HostIdentity` or any mount has `metadata=host` (the warning needs the euid). `getgroups` after lockdown is not assumed to be allowed.
- New helper in `identity.go`:
  ```go
  // hostExecUser returns the guest user for HostIdentity. Home comes from the
  // guest passwd entry of the uid, or "/".
  func hostExecUser(id hostIdentity, passwd []byte) execUser
  ```
  `ExtraGIDs` = `id.groups` with duplicates removed (keep the primary gid if listed; Linux allows it).
- `guestUser` (`identity.go:35`): if `s.cfg.HostIdentity`, read passwd as today, `user := hostExecUser(s.hostIdent, passwd)`; if `user.UID == 0 && user.GID == 0 && len(ExtraGIDs) == 0` return root creds (rungvx running as host root), else `auth.NewUserCredentials(...)` with nil caps as today (no capabilities for a non-root uid).
- `resolveExecCredentials` (`control_exec.go`): when `spec == ""` and `s.cfg.HostIdentity`, use the host identity; when `spec == "host"`, use the host identity too (so `rungvx exec -u host` works). Keep the `privileged` handling as is.
- Warning: in `kernel_runner.go` right after `guestUser` (line 425), if `s.anyHostMetadataMount()` and `user.UID != 0 && user.UID != s.hostIdent.uid`, write the warning. Add `func (s *Sandbox) anyHostMetadataMount() bool` iterating `s.cfg.mountList()`.

Name collision: the keyword is the exact string `host` on the CLI only. The SDK uses the separate bool, so no guest user name is shadowed in the SDK. On the CLI, a guest user literally named `host` is still reachable by uid number (document in the flag help).

### 3.6 Creating files and directories

Common helper in `hostmeta.go`:
```go
// hostCreateMode returns the mode that a guest create asks for on the host.
// The Sentry already applied the guest umask. hostfs never sets the
// set-user-ID bit, nor the set-group-ID bit on a non-directory (section 5).
func hostCreateMode(mode uint32, dir bool) uint32 {
    m := mode & 0o7777 &^ linux.S_ISUID
    if !dir {
        m &^= linux.S_ISGID
    }
    return m
}
```

**Umask.** The guest umask comes from the guest task (`FSContext().Umask()`) and is applied by the Sentry syscall layer (sys_file.go 78, 215, 1069). The host kernel then applies the host process's umask again on `openat`/`mkdirat`. Fix: after the create, compare the host mode with the wanted mode and `fchmod` when they differ, unless the parent has a default ACL. With a default ACL the host kernel ignores the umask and derives the mode from the ACL; overriding it would break ACL inheritance. The guest umask has still been applied in that case (the Sentry cannot know about the ACL); document as a known difference.

Cost: zero extra calls when the host umask removes no bit that the guest wanted. Typical case: host umask 022, guest umask 002 -> group-write fixup on every create (one `fgetxattr` on the parent + one `fchmod` + one `fstat`). Advice in the docs: run rungvx with the umask the guest uses (for shared group trees, 002) to avoid the extra calls.

**Regular files** (`createFileLocked`, `workspace_open.go:172-208`). In host mode:
1. Skip `checkMetaRoom` (179) and `putRec` (202-203).
2. `want := hostCreateMode(perm, false)`.
3. Open with `os.FileMode(want & 0o777)` instead of `0o600` (191). Note `openIn` passes only `perm.Perm()` (`inode_unix.go:268`), so special bits never reach `openat`; the fixup sets them.
4. `info := fstat(f)` (already done at 195).
5. `if info.perm&0o7777 != want && !w.host.hasDefaultACL(pin.h) { fchmod(f, want); info = fstat(f) }`. On fchmod error: close, unlink, return the error (same cleanup as 197-198).
6. Return `entry{attr: w.hostAttr(rel, info), info: info, key: w.keyOf(rel, info)}`. The `uid`/`gid` arguments are ignored: the host kernel picks the owner (host euid) and group (egid, or the parent group under setgid).

The fd returned by the create is `O_RDWR` even when `want` has no write bit; Linux allows that for the creating open (inference from open(2) semantics). The guest `open(O_CREAT|O_WRONLY, 0444)` then writes as on Linux.

**Directories** (`mkdir`, `workspace_open.go:287-326`). In host mode:
1. Skip `checkMetaRoom` (296) and `putRec` (321).
2. `want := hostCreateMode(mode, true)`. `MkdirAt` already ORs in `S_ISGID` when the parent is setgid (`vfs_mutate.go:131-133`, now using real host attrs).
3. `w.host.mkdirPermAt(pin.h, leaf, want&0o1777 | 0o700)`. The `0o700` keeps the owner able to open the directory for the fixup and for hostfs's own pin (pins open directories `O_RDONLY`, `inode_unix.go:213`).
4. `info := lstatAt(pin.h, leaf)` (always in host mode; today only when `!pathKeys`).
5. If `info.perm&0o7777 != want` and no default ACL on the parent (or `want&0o700 != 0o700`, which always needs the fixup): open the new directory with `w.host.openDirAt(pin.h, leaf)`, `fchmod` its fd to `want`, `closeDir`. On error: `rmdirAt` and return it.
6. Kernel adds `S_ISGID` itself under a setgid parent; `want` already has it, so no fixup is triggered by that bit.

**Special nodes** (`mknodLocked`, `special_node.go:125-156`; `MknodAt` 169-192):
- `S_IFSOCK`, `S_IFIFO`: create the empty placeholder with `want := hostCreateMode(perm, false)` instead of `0o600` (142) via `host.open(..., os.FileMode(want&0o777))` plus the same fixup, then `putRec(key, POSIXAttr{Mode: type|want, Rdev: 0}, rel)` into the memory-only table. UID/GID in the record are ignored (3.4 reads them from the host).
- `S_IFCHR`, `S_IFBLK`: return `errNotPermitted` (`EPERM`) in host mode. The host user cannot create device nodes; Linux returns `EPERM` without `CAP_MKNOD`.
- Whiteouts: `RenameAt` with `RENAME_WHITEOUT` returns `EPERM` in host mode before any change (check at the top of the whiteout branch, `vfs_mutate.go:309-316`). Host-mode mounts are never overlay upper layers (overlay uppers are ext4lite, `mounts.go:211-218`).

**`O_TMPFILE`** (`createTmp`, `tmpfile.go:95-158`): after the anonymous or named temp file is created, in host mode `fchmod(f, hostCreateMode(perm, false))` and build `entry.attr` from `fstat`. `linkTmp` (183-224): skip `checkMetaRoom` and the `putRec` at 216 in host mode; the rename gives the file its name and the host already holds its mode.

**Workspace API used by gvx internals** (`WriteFile`, `MkdirAll`, `OpenFile`, `Mkdir`): they pass explicit modes and uid/gid 0. In host mode the modes go through the same paths; uid/gid are ignored. No umask is applied (the caller is gvx, not a guest task).

### 3.7 chmod, chown, chgrp

New host calls (hostOps, `host_ops.go:23-37`, implemented in new `hostmeta_linux.go`; stubs returning `errHostUnsupported` in new `hostmeta_other.go` with `//go:build !linux`):
```go
// chmodChildAt sets the mode of the regular file or directory name in dir.
// It opens the entry with O_NOFOLLOW beneath dir and calls fchmod(2).
chmodChildAt(dir hostDirHandle, name string, isDir bool, mode uint32) error
// chownChildAt sets the group, and the owner when uid >= 0, of the entry
// name in dir, including a symbolic link, with fchownat(AT_EMPTY_PATH|
// AT_SYMLINK_NOFOLLOW) on an O_PATH|O_NOFOLLOW descriptor. -1 keeps a value.
chownChildAt(dir hostDirHandle, name string, uid, gid int) error
// fchmodFile sets the mode of an open file.
fchmodFile(f *os.File, mode uint32) error
// mkdirPermAt is mkdirAt with an explicit mode.
mkdirPermAt(dir hostDirHandle, name string, perm uint32) error
// hasDefaultACL reports whether the directory carries a default POSIX ACL.
hasDefaultACL(dir hostDirHandle) bool
// utimensAt sets times like chtimesAt, but keeps UTIME_NOW (section 3.10).
utimensAt(dir hostDirHandle, name string, at, mt hostTime) error
```
Linux implementation details:
- `chmodChildAt`: `checkChildName(name)`. Regular: `openatRetry(dir, name, O_RDONLY|O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC, 0)`; on `EACCES` retry with `O_WRONLY|...`; then `unix.Fstat` and require `S_IFREG` (else `ENXIO`/`EISDIR` as `openIn` does); `unix.Fchmod(fd, mode)`; close. Directory: `openatRetry(dir, name, O_RDONLY|O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC, 0)`, then `Fchmod`. A symlink at `name` makes `openat` fail with `ELOOP`, which maps to `ErrPathTraversal`; callers never call it for symlinks.
- Why `fchmod` on an opened fd and not `fchmodat`/`fchmodat2`: seccomp cannot inspect path strings, so any `*at` chmod rule would also accept an absolute path, and Landlock does not cover chmod. A compromised Sentry could then chmod any file the user owns anywhere (for example make a private key group-readable). `fchmod(fd)` is already allowed and only reaches files the process could open under Landlock and `RESOLVE_BENEATH`. **No new seccomp rule.**
- Cost of that choice: a file whose owner has neither read nor write permission (mode `0o0xx`, `0o1xx`) cannot be chmodded by path. It returns `EACCES`. Linux would allow it. Documented limitation; `fchmod` on a guest fd that is already open works (next point). Directories without owner read cannot be chmodded either; hostfs cannot use such directories anyway (pins need read).
- `chownChildAt`: `fd := openatRetry(dir, name, O_PATH|O_NOFOLLOW|O_CLOEXEC, 0)` (openat2 with `RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS` returns an O_PATH fd for a trailing symlink when `O_NOFOLLOW` is set, per openat2(2)); `unix.Fchownat(fd, "", uid, gid, AT_EMPTY_PATH|AT_SYMLINK_NOFOLLOW)`; close. The flags exactly match the existing runsc rule (`config_main.go:492-498`).
- `hasDefaultACL`: `n, err := unix.Fgetxattr(int(dir), "system.posix_acl_default", nil)`; true only when `err == nil && n > 0`. `ENODATA`, `EOPNOTSUPP` and other errors give false.
- `mkdirPermAt`: same as `mkdirIn` with the mode argument. Refactor `mkdirIn(parent, name, rel)` to `mkdirIn(parent, name, rel, perm)`; existing callers pass `0o700`.
- `countingHost` (`export_test.go:54`) gets counting wrappers for all six, so tests can assert call counts.
- `singleHost` needs nothing (embeds the backend; host mode rejects single-file).

Workspace level. `setAttr` (`workspace_open.go:361-424`) gets a host-mode branch before the record logic, and a new signature that carries the guest's open handle:
```go
func (w *Workspace) setAttr(rel string, mode, uid, gid *uint32, h *hostHandle) error
```
(update the three callers: `Chmod`, `Chown`, `dentry.setAttr`; `Chmod`/`Chown` pass nil.)

Host-mode branch (under `w.mu.Lock()` as today, after `checkWritableLocked` and `lookupLocked`):
1. `e.virtual` cannot happen in host mode (no virtual records). Return `errNotPermitted` defensively.
2. **Owner**: if `uid != nil && *uid != e.info.uid` return `errNotPermitted` (`EPERM`) with no host call. This holds even when rungvx runs with `CAP_CHOWN`: the mode never gives files away.
3. **Group**: `g := -1; if gid != nil && *gid != e.info.gid { g = int(*gid) }`. If `uid != nil || gid != nil` (a chown call, even a no-op), call `w.host.chownChildAt(pin.h, leaf, -1, g)` (root `.`: use `w.rootPin.h` with name... see note below). The host kernel decides: `EPERM` when the host process does not own the file or is not a member of the group. A no-op `chown(-1,-1)`-equivalent still reaches the host so the kernel updates ctime and clears set-id bits on non-directories, as Linux does.
4. **Mode** (`mode != nil`, not a symlink): `m := hostChmodMode(*mode, e.isDir())` where `hostChmodMode` strips `S_ISUID` always and `S_ISGID` on non-directories (section 5). If `h != nil`, `f, err := h.acquire()` (`host_handle.go:108`), `w.host.fchmodFile(f, m)`, `h.release()`; else `w.host.chmodChildAt(pin.h, leaf, e.isDir(), m)`. Symlinks: ignore mode, as today (`workspace_open.go:385-403`).
5. Order: owner check, then group, then mode. Linux clears set-id bits on chown; doing chmod after chgrp keeps an explicit mode request intact.
6. No `putRec`, no `propagateLinkAttrLocked` (hard links share the inode on the host).
7. Invalidate: the caller (`dentry.setAttr`) already calls `d.inode.invalidateMeta()`; `setStat` refreshes from the host (`vfs_stat.go:73-74`).

Root of the mount (`rel == "."`): there is no parent pin. Use the root fd: for chmod call `fchmodFile` on a dup of `w.host.rootDir()` (or add a `chmodRoot`/`chownRoot` variant that uses `rootFD()` with `AT_EMPTY_PATH` for chown and `Fchmod(rootFD)` for chmod). Spec choice: add `chmodDirFD(dir hostDirHandle, mode)` and `chownDirFD(dir hostDirHandle, uid, gid)` helpers and use them with `w.rootPin.h` for `.`, and with an acquired pin for any directory (cheaper than opening the directory again). So: directories use their pin fd; regular files use `chmodChildAt`/`chownChildAt`; symlinks use `chownChildAt` only.

VFS level (`vfs_stat.go`):
- `setStat` (52-75): pass `h` into `applyModeAndOwnerStat(opts, e, h)`. File-description callers already pass their handle (`directory.go:44-46` `fileDescription.SetStat` passes `fd.h`).
- `applyModeAndOwnerStat` (94-118): in host mode **ignore `opts.ClearPrivs`**. It is set by `truncate`, `ftruncate` and `chown` (`sys_file.go:1330, 1359, 1433`); in host mode the host kernel clears set-id bits itself on host truncate, write and chown by an unprivileged process. Only an explicit `STATX_MODE` produces a chmod.
- `dentry.setAttr` (154-178): pass `h`. Dead dentry (unlinked file with an open fd) in host mode: if `h != nil` apply mode via `fchmodFile(h)` and group via `fchownat(fd,"",-1,g,AT_EMPTY_PATH)` on the handle's fd (add `fchownFile(f, uid, gid)` to the host calls, same seccomp rule), then refresh the inode snapshot from `h.fstat`. If `h == nil` return `ENOENT`.
- `vfs.CheckSetStat` (54) stays: it uses real host attrs now, so for a guest running as the host identity it mirrors the host decision; for guest root it passes and the host decides.

Exact `chown` semantics in host mode (guest view), given current host owner `U`, group `G`, host euid `E`:

| Guest call | Sentry check (guest creds) | hostfs | Host kernel | Result |
|---|---|---|---|---|
| `chown(f, U, -1)` or `chown(f, -1, -1)` | passes for owner or root | `fchownat(-1,-1)` | allowed for owner; clears suid/sgid on non-dirs | 0 |
| `chown(f, X != U, *)` | root passes; non-root `EPERM` | `EPERM`, no host call | not reached | `EPERM` |
| `chgrp(f, G2)`, `E` owns `f`, `E` in `G2` | passes (host identity, or root) | `fchownat(-1, G2)` | allowed | 0 |
| `chgrp(f, G2)`, `E` not in `G2` | root passes; host-identity guest gets `EPERM` from the Sentry | `fchownat(-1, G2)` | `EPERM` | `EPERM` |
| `chgrp(f, G2)`, `E` does not own `f` | root passes | `fchownat` | `EPERM` | `EPERM` |
| `chmod(f, m)`, `E` owns `f` | passes | open + `fchmod(m')`, `m'` = `m` without suid (and sgid on files) | allowed | 0 |
| `chmod(f, m)`, `E` does not own `f` | root passes | open + `fchmod` | `EPERM` | `EPERM` |

### 3.8 Symbolic links

Creation (`symlink`, `workspace_open.go:479-526`). In host mode, after `checkParentDirLocked` and `createTargetLocked` (unchanged):
```go
if w.hostMeta {
    pin, err := w.parentPinLocked(rel)
    if err != nil { return err }
    defer w.releasePin(pin)
    if err := w.host.symlinkAt(pin.h, leaf, target); err != nil { return err }
    parent, name := splitParent(rel)
    w.setAlt(parent, name, leaf)
    w.addDirNameLocked(parent, name, leaf)
    return nil
}
```
- Every target that passes `validateGuestSymlinkTarget` is created verbatim on the host, including absolute and escaping targets. Reason: there is no virtual store to fall back to, and the goal is host-write semantics (a guest `python -m venv` makes `bin/python -> /usr/bin/python3`, which must exist on the host). `ENAMETOOLONG` and other host errors go back to the guest.
- No `withMetaExclusiveLocked`, no `canMaterializeSymlinkLocked`, no record. The owner is the host euid; the group follows the host rule. `lchown` goes through 3.7 (`chownChildAt` on an O_PATH|O_NOFOLLOW fd).

Visibility of host links back to the guest stays the job of the visibility rule (`workspace_lookup.go:360`, `symlink_demote.go:191`), owned by the sibling patch (`hostfs-absolute-symlinks`, `symlinks=host`, helper `hostSymlinkVisible(rel, target)`):
- Without the sibling patch: a guest-created absolute or escaping link exists on the host but `lstat` from the guest returns `EACCES` (measured behaviour for such host links). Relative contained links work.
- With the sibling patch: `metadata=host` should be combined with `symlinks=host`. Spec: in pkg/gvx and hostfs, accept `SymlinkMode` empty or `SymlinkHost` together with `MetadataHost`; reject `virtual` and `contained` (they need `.gvx_meta`). Open question 1: make `metadata=host` imply `symlinks=host`.
- Merge order recommendation: sibling patch first, then this one. If this one lands first, keep the visibility gap documented.

Rename and exchange in host mode never demote (there is nowhere to demote to):
- `renameHostEntryLocked` (`workspace_mutate.go:142-341`): host mode skips `withMetaExclusiveOrReuseLocked`'s lock use (it is nil-safe after 3.2), `syncMetaIfChangedLocked` (no-op), the virtual-source branch (148-156, `hasNames()` false), and in the `hostKindSymlink` case (240-263) skips the `safe` test and `demoteSingleSymlinkRenameLocked`; in the `hostKindDir` case (265-319) sets `cands = nil` instead of calling `scanDirHostSymlinksLocked`. This also removes a full subtree walk from every directory rename (inference: a speed-up on large trees).
- `exchangeLocked` (`rename_flags.go:158-342`): same, skip `demoteA/demoteB` decisions and `demoteCandidatesInPlaceLocked`.
- `moveRecordLocked` still runs (only socket/FIFO records can exist).
- Consequence: an escaping relative host link moved by the guest changes what it resolves to on the host. The sibling patch prevents that in `symlinks=host` by demoting; host mode cannot. Covered in section 5.

### 3.9 Residual in-memory metadata (sockets and FIFOs)

What remains in `w.meta` in host mode: records for socket and FIFO placeholders only. Never flushed, never shared with other sandboxes, lost at exit.

Justification:
- The host user cannot create a host socket for a guest endpoint, and seccomp allows `mknodat` only for `S_IFREG` and `S_IFCHR 0:0` (`config_main.go:539-552`). hostfs also never opens non-regular host files (`openIn`, `inode_unix.go:281-291`).
- Unix sockets bound inside a workspace are common (build daemons, `git fsmonitor` sockets under `.git`). Refusing them breaks real tools.
- The placeholder keeps today's model and code (`placeholderType`, `special_node.go:77`).

Accepted costs (document them):
- After a crash or restart, a leftover placeholder appears as an empty regular file with the socket's mode. Most tools unlink stale sockets before `bind`.
- A second sandbox on the same directory sees the placeholder as an empty regular file.

### 3.10 Timestamps

- `utimensat` already reaches the host (`chtimesHostLocked`, `workspace_mutate.go:747-762`; `chtimesIn`, `inode_unix.go:580-596`).
- Problem (source): `applyTimestampStat` (`vfs_stat.go:120-144`) turns `UTIME_NOW` into an explicit time with `statxTime`. On the host, setting an explicit time needs ownership; `UTIME_NOW` needs only write permission. A guest `touch` on a group-writable file owned by a teammate passes the Sentry check and then fails with `EPERM` on the host (inference; e2e case E10).
- Fix in host mode: keep `UTIME_NOW`. New type in `hostmeta.go`:
  ```go
  // hostTime is one time argument of utimensat: unset, now, or a time.
  type hostTime struct {
      set, now bool
      t        time.Time
  }
  ```
  `applyTimestampStat` builds `hostTime` values (`now` when `Nsec == linux.UTIME_NOW`) and in host mode calls new `w.chtimesHost(rel, at, mt hostTime)`, which uses `w.host.utimensAt` (Linux: `unix.UtimesNanoAt(dirfd, name, ts, AT_SYMLINK_NOFOLLOW)` with `Nsec: UTIME_NOW` or `UTIME_OMIT`). Root `.`: call `UtimesNanoAt(rootFD, ".", ts, AT_SYMLINK_NOFOLLOW)` directly (bypasses `checkChildName`). Seccomp: the existing embedder rule (`syscallfilter_linux.go:225-230`) allows any times with `AT_SYMLINK_NOFOLLOW`.
- `chtimes` record handling (`workspace_mutate.go:718-725`) is skipped in host mode.
- Reported times: host atime, mtime, ctime, btime (no record overrides, 3.4).

### 3.11 Extended attributes

- `user.*` on regular files and directories: native, unchanged path (`nativeXattrFor`). In host mode **no fallback** to the meta store when the host refuses: return the host error (`nativeXattrError`). Same for remove.
- Every other namespace (`trusted.*`, `security.*`) and any xattr on symlinks, sockets and FIFOs: return `EOPNOTSUPP`. Reason: hostfs never writes those namespaces to the host (`xattr.go:37-39`, the host kernel would honour `security.capability`), and there is no persistent store. `EOPNOTSUPP` makes `cp -a`, `rsync -X` and `tar --xattrs` skip quietly, where `EPERM` would be reported as an error.
- `xattrGet`/`xattrList` in host mode skip `metaXattrsLocked` (always empty).
- Limitation (source): `withXattrFD` opens regular files `O_RDONLY` (`xattr_linux.go:94`). A file without owner read cannot get `user.*` xattrs even though Linux allows `setxattr` with write permission. Unchanged; document.
- POSIX ACLs: unchanged in v1 (`GetPosixACLAt` none, `SetPosixACLAt` `EOPNOTSUPP`). Host ACLs still apply on the host side. See 3.13 and open question 4.

### 3.12 Checkpoint and restore

- `filesystem` struct (`vfs.go:~131`): add `hostMeta bool` next to `singleFile`, set in `GetFilesystem` (`vfs.go:89-98`) from `ws.HostMetadata()`. Savable; regenerate autogen.
- `CompleteRestore` (`save_restore.go:449`): after the single-file check (458-460) add `if ws.HostMetadata() != fs.hostMeta { return vfs.ErrCorruption{Err: fmt.Errorf("hostfs: metadata mode mismatch for workspace %v", fs.uniqueID)} }`.
- Socket/FIFO records are lost with the old process. Without them, the lookup in the refresh loop (520-551) sees a regular file where the inode is `hostKindSpecial`, and fails with `ErrCorruption` at 532-536. Fix: before that loop, in host mode, for each restored inode with `kind == hostKindSpecial`, `!unlinked`, `savedRel != ""`, call new `ws.reseedSpecial(savedRel, ino.snapshot().attr)`: lstat the placeholder through its parent pin, require a regular file of size 0, then `putRec(keyOf(rel, info), POSIXAttr{Mode: specialFileType(attr.Mode) | info.perm&0o7777, Rdev: attr.Rdev}, rel)`. Missing or non-empty placeholder: return the lookup error, which ends as `ErrCorruption` like any vanished file today.
- Do not take the single-file "preserve saved attr" branch (537-545) in host mode: attrs come from the host.
- Reopen of guest fds (`reopenInodeHandle`, 422-446) uses the saved access mode. In host mode a file whose mode the guest reduced after opening it (for example opened `O_RDWR`, then `chmod 0444`) cannot be reopened and restore fails with `ErrCorruption`. Linux keeps the old fd working. Document; do not fix in v1.
- `stageUnlinkedBacking` (202-259) writes `~gvx~` staging files 0600 into the mount root. In a shared group directory where the user cannot write the root, checkpoint of unlinked-but-open files fails. Pre-existing; document.
- pkg/gvx restore re-opens mounts from the same `Config` (`openMountsWithMode(forRestore)`), so the option is carried by the restore command line. The mismatch check above catches a different value.

### 3.13 Sentry checks versus host checks

Rule: the host kernel is the final authority. The Sentry check must never be looser than needed to stay safe, and should not be stricter than the host.

- Guest = host identity: both checks use the same uid, gid, groups and mode. Agreement except POSIX ACLs (Sentry passes `nil` ACL, `vfs.go:464`), NFS AUTH_SYS group truncation (below), and directory traversal (below).
- Guest root: the Sentry allows; the host decides. No double denial; errors are host errors (`EACCES`, `EPERM`) passed through `translateHostError`.
- Other guest uid: double denial on files the host user owns. Covered by the warning (3.5).
- POSIX ACLs on the host that grant access beyond the mode bits: the Sentry denies. Optional commit C9 (section 9) adds an ACL-aware retry: when `checkPermissions` would fail in host mode, read `system.posix_acl_access` with `fgetxattr` (directory: pin fd; regular file: `openChildAt O_RDONLY` like `withXattrFD`, or skip if unreadable), parse with `vfs.ParsePosixACL` (`pkg/sentry/vfs/posix_acl.go:309`), and re-run `vfs.GenericCheckPermissions` with that ACL. Only on the deny path, so the fast path does not change. Cache per inode for `cacheTTL`.
- Directory traversal (source, pre-existing): hostfs pins every directory with `O_RDONLY|O_DIRECTORY` (`inode_unix.go:213`, `:158`), which needs read, not execute. A directory with mode `--x` for the user can be traversed by the host user but not by hostfs. Not fixed here (it needs `O_PATH` pins, a larger change); listed as a follow-up.
- NFSv3 `sec=sys` (inference): AUTH_SYS carries at most 16 supplementary groups. Unless the server resolves groups itself (for example `rpc.mountd --manage-gids`), the server may deny access that the client-side check (Sentry and host kernel) allows. The guest then sees the server's `EACCES`/`EPERM`. Same as for host processes of that user; not a gvx difference.

### 3.14 Read-only mounts

- `metadata=host,readonly` is allowed and useful: it fixes the measured non-root denial on group-owned read-only trees with no writes at all.
- Nothing changes on the host: `checkWritableLocked` (`workspace_open.go:33-49`) returns `ErrReadOnly` before any host call; `setStat` returns `EROFS` (`vfs_stat.go:61-63`).
- `.gvx_meta` is neither read nor its lock opened (today a read-only mount may open an existing lock file read-only, `metastore.go:280-289`).

### 3.15 Other interactions

- **Hard links** (`link`, `workspace_mutate.go:449-540`): skip `checkMetaRoom` and `putRec` for path keys (520-533) in host mode. The host shares mode and owner across names. `fs.protected_hardlinks` is enforced by the host kernel and mirrored by `vfs.MayLink` with real attrs. Linking a symlink stays `EPERM` (pre-existing gap).
- **Rename across directories**: plain `renameat`; the group does not change (POSIX), setgid of the new parent does not apply to moved files, as on Linux. Directory rename across parents needs write permission on the moved directory (Sentry check at `vfs_mutate.go:249`, host check in the kernel).
- **Sticky directories**: `CheckDeleteSticky` (`vfs_mutate.go:160`) uses real owners; the host enforces too.
- **setgid directories**: group inheritance by the host kernel (measured: works today). `newOwner` now sees the real setgid bit, so the Sentry-side dentry state matches.
- **Mixed modes on one directory**: two mounts of the same host path with different `metadata` values are rejected (4.2). Two sandboxes, one per mode, on the same directory are not detected; the default-mode one keeps its `.gvx_meta` and sees host-mode files with their real mode and `0:0`. Document.
- **Nested mounts with different modes**: rejected (4.2), because the outer default-mode mount would create 0600 files and records inside the inner host-mode tree.
- **inotify/host watcher**: unchanged. Host-side chmod by other users becomes visible within the 1 s attribute cache (`cacheTTL`).
- **mmap handle upgrade** (`mapping_reopen.go:91-121`): reopens by path with the needed access. With real modes a reopen can fail after the guest removed its own access. Document.
- **Live bind attach** (`rungvx mount add`, `control_mount.go:494`, `openfd_unix.go:33`) and rpcfs (`rpcfs_local.go:117`): out of scope; they always use the default mode.
- **Landlock**: no change. RW mounts already grant `MAKE_REG`, `MAKE_DIR`, `MAKE_SYM`, `MAKE_SOCK`, `MAKE_FIFO`. `fchmod`/`fchownat`/`utimensat` on fds that hostfs holds are not Landlock-controlled. The `O_RDONLY`/`O_WRONLY` open in `chmodChildAt` is Landlock-checked like any other hostfs open (`READ_FILE`/`WRITE_FILE` on the mount).
- **Seccomp**: no change (3.7). Add a test that pins the rules this mode relies on (7.3).

---

## 4. pkg/gvx and pkg/rungvx plumbing

### 4.1 Types and fields (`pkg/gvx/mounts.go`, `config.go`)

```go
// MetadataMode selects where hostfs keeps file metadata for a host directory mount.
type MetadataMode string

const (
    // MetadataVirtual keeps guest modes, owners and symbolic links in .gvx_meta.
    // Host files stay owner-only. It is the default when the mode is empty.
    MetadataVirtual MetadataMode = "virtual"
    // MetadataHost passes modes, group changes, symbolic links and timestamps
    // to the host and reports the real host owner, group and mode. Linux only.
    MetadataHost MetadataMode = "host"
)

func parseMetadataMode(m MetadataMode) (MetadataMode, error)   // "" -> virtual
func hostfsMetadataMode(m MetadataMode) hostfs.MetadataMode
```
- `Mount.Metadata MetadataMode` after `SymlinkMode` (mounts.go:182). Doc: directory bind mounts only; Linux only; excludes `MetaDir` and `SymlinkMode` other than empty (and `SymlinkHost` after the sibling patch); mounts of one host path must agree.
- `Config.WorkspaceMetadata MetadataMode` next to `WorkspaceSymlinkMode` (config.go:426-429); `mountList` (mounts.go:1194-1206) copies it into the `/workspace` mount.
- `Config.HostIdentity bool` (3.5).

### 4.2 Validation

- `ParseMount` (313-535): new key `metadata` (case `"metadata"` next to `"symlinks"` at 377-389): duplicate check, value required, lower-case, `parseMetadataMode`. After the loop: allowed only for `kind == MountBind` (error text `metadata applies to directory bind mounts only`); with `hasSymlinks` -> error `metadata=host cannot be combined with symlinks=%s` (allow `symlinks=host` once the sibling patch lands); `runtime.GOOS != "linux"` and value `host` -> error `metadata=host is supported on Linux hosts only`. Set `m.Metadata`.
- `ParseVolume` (231-259): extend the third field to a comma list. Tokens: `ro`, `rw` (at most one of them), `metadata=virtual|host`. `metadata=` is valid only for host-path sources (`isHostPathSource`); for a named volume -> error. Update the error text at 245 and at 274 (`expected src:dst[:ro|rw][,metadata=host]`). Note the sibling spec chose not to extend `-v` for `symlinks=`; see open question 3. If the owner declines `-v` support, drop this item; `--mount` covers every case.
- `validateBindSource` (992-1007): `kind == hostPathFile && m.Metadata != ""` -> `bind source %q is a regular file: metadata applies to directory mounts only`.
- `validateMounts` (644-690): `WorkspaceMetadata` requires `WorkspacePath`; parse it; Linux-only check; reject `WorkspaceMetadata == host` with `WorkspaceMetaDir != ""` or `WorkspaceSymlinkMode` not empty/host. For every `Mounts[i]` with `Metadata == host`: same `MetaDir`/`SymlinkMode` checks, and `Kind == MountBind` (a `MountVolume` with `DriverHostfs` is rejected in v1).
- `validateHostMountPlacements` (1291-1408): add `metadata MetadataMode` to `hostMountPlacement`. In the pair loop:
  - `sameHost && effMetadata != prev.metadata` -> `mounts %s and %s share host path %q with conflicting metadata settings`.
  - `effMetadata != prev.metadata && (hostPathContainsStrict(hostPath, prev.hostPath) || hostPathContainsStrict(prev.hostPath, hostPath))` -> `mounts %s and %s nest host paths with different metadata settings` (open question 5).
- `openMountsWithMode` (1595-1625): pass `Metadata: hostfsMetadataMode(m.Metadata)` in `hostfs.OpenOptions`. The `workspaceKey` (path, file, readOnly) needs no metadata field because conflicting modes never reach this point.
- Validation runs before lockdown and before any directory is created, as today.

### 4.3 `rungvx cp` with owners

`control_fs.go:577-599` `applyOwnerAndTime` sends uid/gid, mtime and mode in one `SetStatAt`. In host mode an owner change returns `EPERM` and the mode and time are then not applied. Change: call `SetStatAt` twice: first owner only (ignore the error as today), then mode and time. No behaviour change in default mode (both calls succeed there).

### 4.4 rungvx

- `run_flags.go:256` `--mount` help: append `[,metadata=virtual|host]`.
- `-v` help (`run_flags.go:253-255`): `src:dst[:ro|rw][,metadata=host]` if 4.2's `-v` item is accepted.
- `run_flags.go:274-276` `-u/--user` help: `Run as user[:group], by name or number; "host" runs as the host user and groups`.
- Config build at `run_flags.go:558`: `if u := strings.TrimSpace(f.user); u == "host" { cfg.HostIdentity = true } else { cfg.User = u }`.
- `exec.go:72`: no code change; the spec string `host` reaches `resolveExecCredentials`, which handles it (3.5). Update the help text the same way.
- No new `-workspace-metadata` flag (same choice as the sibling spec for `symlinks=`): use `--mount type=bind,src=DIR,dst=/workspace,metadata=host` without `-workspace`.
- `completion.go`: no new flags.

---

## 5. Security analysis

Claim: host mode cannot let the guest do anything on the host that the host user could not do with the same host process, and it adds no new system call to the lockdown allowlist. It does widen what guest code can leave behind on the host, compared with the default mode. Both parts in detail.

**Why it cannot exceed the host user's rights (source + inference):**
1. Every host change is made by the rungvx process with its own credentials: the real uid, gid and supplementary groups, no capabilities (unprivileged, `CLAUDE.md`). The host kernel and the NFS server check every `openat`, `mkdirat`, `fchmod`, `fchownat`, `utimensat`, `symlinkat` and `renameat`. Host mode adds no code path that bypasses them.
2. chown to another uid is refused by hostfs before any host call (3.7), so even a rungvx started with `CAP_CHOWN` does not give files away. chgrp is limited by the host kernel to groups of the process. `root_squash` does not matter: the process is never root.
3. No path-following: chmod opens with `O_NOFOLLOW` through `openat2(RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS)` relative to a pinned directory, then uses `fchmod(fd)`; chown uses an `O_PATH|O_NOFOLLOW` fd with `AT_EMPTY_PATH|AT_SYMLINK_NOFOLLOW`; create uses `openat2` with the same resolve flags; `mkdirat`, `symlinkat`, `utimensat` take a pinned dir fd and a single checked component (`checkChildName`). A host process racing to swap an entry for a symlink cannot redirect any of these outside the mount.
4. Seccomp is unchanged. `fchmod(fd)`, `fchownat(fd, ..., AT_EMPTY_PATH|AT_SYMLINK_NOFOLLOW)`, `mkdirat`, `symlinkat`, `utimensat(..., AT_SYMLINK_NOFOLLOW)` and `fgetxattr` are already allowed for any RW host mount (`config_main.go:465-557`, `syscallfilter_linux.go:225-230`). A compromised Sentry therefore gains no new host call. The deliberate choice of `fchmod(fd)` over `fchmodat2` (3.7) is what keeps this true: an `*at` chmod rule would let a compromised Sentry chmod any user-owned file outside the mounts, because seccomp cannot check path strings and Landlock does not cover chmod.
5. Landlock is unchanged and still limits every open, create and rename to the mounts.
6. The guest never resolves a host symlink through hostfs (`RESOLVE_NO_SYMLINKS`); guest-created host links do not let the guest reach anything new.

**What host mode widens (compared with the default mode), and the mitigations:**
- Guest code can leave host files with group- or world-accessible modes, and real host symlinks with any target. That is the point of the mode, but untrusted guest code can now, for example, make a file in a shared group tree world-writable, or plant `out -> /home/<user>/.bashrc` that a host-side build later writes through. The default mode blocks both (0600 files, contained-only links). Document this in the option's doc text: use host mode for trusted workloads or read-only.
- set-user-ID: hostfs strips `S_ISUID` on every create and chmod, and `S_ISGID` on non-directories (`hostCreateMode`, `hostChmodMode`). Without this, guest code could leave a set-uid-to-the-user binary in a shared tree that other users run as this user. `S_ISGID` on directories is kept because group inheritance is the main use case. The strip is silent, like Linux's own silent `S_ISGID` clearing (open question 2). Many NFS exports are `nosuid` anyway (inference).
- Escaping relative symlinks moved by the guest change their host meaning (3.8). Same risk class as the previous point.
- `user.*` xattrs already reached the host in default mode. No change.

---

## 6. Edge cases (checklist for the implementer)

1. Host umask 022, guest umask 002, guest `mkdir -m 2775` in a setgid dir: host mode must read `2775`, group = parent group (fixup chmod; kernel sets sgid).
2. Guest `open(O_CREAT|O_WRONLY, 0444)` then write: succeeds; host mode `0444`.
3. Guest `mkdir -m 0300`: created as `0700` then fixed to `0300`; later guest operations inside it fail (hostfs needs read to pin). Linux would allow create inside. Known.
4. Guest `chmod 000 f; chmod 644 f`: second call returns `EACCES` (3.7 limitation) unless done through an fd the guest holds open.
5. `chmod u+s f`: returns 0, bit not set. `chmod g+s dir`: bit set.
6. `chown $(id -u) f` and `chown -1:-1`: succeed, clear set-id bits on files (kernel).
7. `chgrp` to a group the user is not in: `EPERM`. To a member group: changes; group-exec set-gid cleared by kernel if applicable.
8. Default ACL on the parent: no fixup chmod; mode from the kernel.
9. `ln -s /abs x`: host link created; guest `lstat x` is `EACCES` until the sibling patch, then shown with `symlinks=host`.
10. `mv dir_with_links elsewhere`: no subtree scan, no demotion.
11. `mkfifo p`, `bind()` a unix socket: placeholders with guest mode; work in this sandbox; empty regular files to others.
12. `mknod c 1 3`: `EPERM`.
13. `touch existing_group_writable_file_owned_by_teammate`: succeeds (UTIME_NOW kept). `touch -d 2020-01-01` on it: `EPERM` (host rule).
14. `setfattr -n user.x` on a file without owner read: `EACCES` (pre-existing `O_RDONLY` open).
15. `setfattr -n trusted.x` as guest root: `EOPNOTSUPP`.
16. Read-only host-mode mount: every write `EROFS`; no host file touched; no `.gvx_meta.lock` opened.
17. Existing `.gvx_meta` in the directory: ignored and hidden; `rmdir` of a directory holding only `.gvx_meta*` follows the existing clutter sweep (unchanged).
18. Hard link: `ln f g; chmod 600 g`: `f` shows `600` too (host inode).
19. Checkpoint with an open socket placeholder, restore: reseed works; restore with `metadata=virtual` fails with "metadata mode mismatch".
20. rungvx run as host root (`euid 0`): `--user=host` gives guest root creds; chown to another uid is still refused by hostfs.

---

## 7. Tests

Run on the macOS dev machine: everything without a Linux build tag. Run on the Linux test host: the rest. Tests that depend on group membership must skip when the process has no second group, and tests of "host refuses" must skip when `os.Geteuid() == 0`.

### 7.1 hostfs unit tests

Existing fixtures to reuse (source):
- `newEnvOpts(t, workspaceOptions)` and `mountEnv(t, ws, dir)` (`vfs_test.go:57`, `:88`); `env` helpers `pop`, `fpop`, `host`, `mkdir`, `open`, `writeFile`, `stat`, `lstat`, `unlink`, `rename`, `link`, `readdir` (`vfs_test.go:152-253`). `env.creds` is root.
- `countingHost` and `newCountEnv` (`export_test.go:54`, `:349`), wired through `workspaceOptions.wrapHost`.
- `plainWS`/`journalWS` (`meta_identity_test.go:249`, `metastore_test.go:75`), `requireMode` (`meta_identity_test.go:265`).
- `assertNoMetaFilesInDir` (in `metadir_test.go`).
- Non-root guest credentials: `auth.NewUserCredentials(auth.KUID(os.Getuid()), auth.KGID(os.Getgid()), extraKGIDs, nil, e.creds.UserNamespace)`, pattern from `owner_fsuid_test.go` (`creds := e.creds.Fork(); creds.FilesystemKUID = 70`).

New helper (in the Linux test file):
```go
// newHostMetaEnv mounts a fresh temporary directory in host metadata mode.
func newHostMetaEnv(t *testing.T, readOnly bool, setup func(dir string)) *env
```
Body: `dir := t.TempDir()` + `filepath.EvalSymlinks`; `os.Chmod(dir, 0o755)`; `setup(dir)` when non-nil; `ws, err := openWorkspace(dir, readOnly, workspaceOptions{coalesce: defaultCoalesceWindow, metadata: MetadataHost, noOrphanGC: true})`; `mountEnv`; cleanup like `newEnvInDirWithOptions` (`metastore_multiprocess_test.go:41-55`). Variant `newHostMetaCountEnv` adds `wrapHost` with a `countingHost`.

**`pkg/sentry/fsimpl/hostfs/hostmeta_test.go`** (no build tag; runs on macOS too):
- `TestHostCreateModeStripsSetID`: table over `hostCreateMode`/`hostChmodMode`: `04755,false -> 0755`; `02755,false -> 0755`; `02775,true -> 02775`; `06777,true -> 02777`; `01777,true -> 01777`.
- `TestParseMetadataMode`: `""`, `virtual`, `host` accepted; `HOST` rejected at this layer (pkg/gvx lower-cases); `bogus` rejected.

**`pkg/sentry/fsimpl/hostfs/hostmeta_other_test.go`** (`//go:build !linux`):
- `TestMetadataHostRefusedOffLinux`: `OpenWorkspaceWithOptions(t.TempDir(), OpenOptions{Metadata: MetadataHost})` fails; error text contains `Linux`.

**`pkg/sentry/fsimpl/hostfs/hostmeta_linux_test.go`** (`//go:build linux`):
1. `TestHostMetaOpenWritesNoMeta`: open RW; create file, mkdir, symlink, chmod, rename, link, unlink; `ws.Sync()`; `ws.Close()`; `assertNoMetaFilesInDir(t, dir)` and no `.gvx_meta.lock`. Use `newHostMetaCountEnv` and assert the counting host saw no `open` of `MetaFileName`/`MetaLockFileName` (count by name in a custom wrapper over `openChildAt`).
2. `TestHostMetaRejectsCombinations`: single-file path, `MetaDir` set, `SymlinkMode: SymlinkContained`, `SymlinkVirtual`: each fails with a clear error.
3. `TestHostMetaStatReportsHostOwner`: setup writes `f` with `os.WriteFile(..., 0o640)`; `e.lstat("f")` gives `UID == os.Getuid()`, `GID == host gid of f` (from `os.Lstat` `Sys().(*syscall.Stat_t)`), `Mode&0o7777 == 0o640`. Same for a directory and for a host symlink (`os.Symlink("f", dir+"/l")`): `lstat` uid/gid equal host lstat.
4. `TestHostMetaCreateUsesGuestMode`: `syscall.Umask(0o022)` for the test process (restore it in `t.Cleanup`; tests in this file must not use `t.Parallel()`); guest `open(O_CREAT, 0o664)` -> host `0664`; guest `mkdir 0o775` -> host `0775`; guest `mknod S_IFIFO 0o660` -> host placeholder `0660` and guest `lstat` type FIFO. Assert with `os.Lstat(e.host(p))`. Also assert counting host: one `fchmodFile` for the file (fixup ran), zero when `Umask(0o002)` is set instead.
5. `TestHostMetaCreateRespectsDefaultACL`: skip unless `unix.Setxattr(dir, "system.posix_acl_default", ...)` succeeds on the temp volume (build a minimal ACL blob: `ACL_USER_OBJ rwx, ACL_GROUP_OBJ rwx, ACL_MASK rwx, ACL_OTHER r-x`); guest create `0o664` with test umask `022`; assert no `fchmodFile` call and host mode equals what `os.Lstat` reports (no fixup).
6. `TestHostMetaSetgidDirInheritance`: skip unless `os.Getgroups()` has a gid other than `os.Getgid()`; setup: `dir/g` with that group (`os.Chown(-1, g2)`) and mode `02775`; guest (host-identity creds) mkdir `g/sub` and create `g/f`: host `sub` has group `g2` and `S_ISGID`; `f` has group `g2`, no `S_ISGID`.
7. `TestHostMetaChmodPassesThrough`: create `f` 0644; `e.vfsObj.SetStatAt(... STATX_MODE 0o600)`; host mode `0600`. Directory: same. Root `.`: chmod `0o750`, host root mode changes (restore after).
8. `TestHostMetaChmodStripsSetuid`: SetStat mode `04755` on `f` -> host `0755`, guest stat `0755`, no error. Directory `02755` -> host `02755`.
9. `TestHostMetaChmodUnopenable`: host `f` mode `0000`; SetStat mode `0644` by path -> `EACCES`. Then open `f` before chmodding to `0000` (guest fd `O_RDONLY` while 0644), chmod via the fd (`fd.SetStat`) to `0000` then `0644`: succeeds (fd path).
10. `TestHostMetaChownOwnerRefused`: SetStat `STATX_UID` to `os.Getuid()+1` -> `EPERM`, counting host shows no `chownChildAt`; to `os.Getuid()` -> 0 and one `chownChildAt` with `(-1,-1)`.
11. `TestHostMetaChgrpMemberAndNonMember`: skip if root or no second group. Member group: host gid changes. A gid the process is not in (pick `65533` after checking it is not in `os.Getgroups()`): `EPERM`, host unchanged. Run both as guest root and as host-identity creds; non-member as host-identity must fail in the Sentry (`EPERM`) with no `chownChildAt` call.
12. `TestHostMetaChownClearsSetID`: skip if root. Host `f` mode `02755` with own group; guest chown to own uid: host mode loses `S_ISGID` (kernel rule), guest stat matches after refresh.
13. `TestHostMetaUtimeNowOnForeignFile`: needs a file owned by someone else; not portable in unit tests. Instead test the plumbing: a counting/recording host wrapper on `utimensAt` asserts `now == true` for a guest `utimensat(NULL)`, and `now == false` with an explicit time. The real permission case is e2e E10.
14. `TestHostMetaSymlinkCreatesHostLink`: guest `SymlinkAt("rel/target", "l")` and `SymlinkAt("/abs/target", "a")`: `os.Readlink` on host gives the targets verbatim; `ws.VirtualSymlinks()` is empty. Guest `lstat("l")` works; `lstat("a")` returns `EACCES` (until the sibling patch; then update the assertion under `symlinks=host`).
15. `TestHostMetaRenameKeepsLinksNative`: host tree `d/up -> ../../x`, `d/abs -> /x`; guest renames `d` to `e/d`: succeeds, both links still native on host, no `scanDirHostSymlinksLocked` call (add a counter hook or assert no `.gvx_meta`), `VirtualSymlinks()` empty. Also `RENAME_EXCHANGE` of two dirs with links.
16. `TestHostMetaHardLinkSharesMode`: link `f` to `g`, chmod `g` 0600, host `f` is 0600, no records in `ws.meta`.
17. `TestHostMetaDevicesAndWhiteoutRefused`: mknod char 1:3 -> `EPERM`; rename with `RENAME_WHITEOUT` -> `EPERM` and both names unchanged.
18. `TestHostMetaXattrs`: `user.k` set/get round trip through the host (`unix.Getxattr` on host path sees it); `trusted.k` as root -> `EOPNOTSUPP`; host refusal (set `user.k` on a FIFO placeholder) -> `EOPNOTSUPP`, nothing stored in `ws.meta`.
19. `TestHostMetaReadOnly`: setup creates `f` 0640; RO open; `lstat` reports host owner/mode; chmod/create/symlink/utimes -> `EROFS`; host `f` unchanged; no `.gvx_meta.lock` opened even when a stale one exists (setup creates an empty `.gvx_meta.lock`; counting host shows no open of it).
20. `TestHostMetaIgnoresExistingJournal`: create a default-mode workspace in `dir`, chmod a file to `0o777` (record only), close. Reopen in host mode: `lstat` shows the host mode (0600), not 0777; the `.gvx_meta` bytes are unchanged after close (compare `os.ReadFile` before/after).
21. `TestHostMetaTmpfile`: `O_TMPFILE|O_RDWR` mode `0o640`, write, `linkat` via the existing tmpfile link path (pattern from the existing tmpfile tests): host mode `0640`, no record.
22. `TestHostMetaSaveRestoreSpecial` and `TestHostMetaSaveRestoreModeMismatch`: follow the pattern in `save_restore_test.go` (use its existing helpers for PrepareSave/CompleteRestore with `WithRestoreWorkspace`). Socket/FIFO placeholder survives restore in host mode; restoring a host-mode filesystem into a default-mode workspace returns `vfs.ErrCorruption` mentioning `metadata mode mismatch`.
23. `TestStatxToHostInfoOwner` (in `inode_unix_test.go` or new `inode_linux_test.go`, `//go:build linux`): `statxInfo` of a temp file has `uid == os.Getuid()` and `gid ==` the host gid.

Optional (commit C9): `TestHostMetaACLGrantsAccess`: skip unless the volume accepts `system.posix_acl_access`; host dir mode `0o700`, ACL grants the test user's second group `r-x`; host-identity guest (with a different fsuid via `Fork()`) can list it in host mode.

### 7.2 pkg/gvx tests

Extend existing files (no new build tags unless stated):
- `mounts_test.go` `TestParseMount` (71): good specs `type=bind,src=/projects/a,dst=/a,metadata=host`, `...,metadata=HOST` (lower-cased), `...,readonly,metadata=host`, `...,metadata=virtual`; expect `Metadata` set on Linux; on other OSes `metadata=host` must error. Bad specs (all OSes): `metadata` without value, duplicate `metadata`, `metadata=bogus`, `type=volume,src=v,dst=/v,metadata=host`, `type=tmpfs,dst=/t,metadata=host`, `type=overlay,...,metadata=host`, `type=bind,...,metadata=host,symlinks=contained`.
- `TestParseVolume` (30), only if `-v` support is accepted: `/projects/a:/a:metadata=host`, `/projects/a:/a:ro,metadata=host`, `/projects/a:/a:rw,metadata=virtual` good; `vol:/a:metadata=host` (named volume), `/projects/a:/a:ro,rw`, `/projects/a:/a:metadata=` bad.
- New `TestMetadataModeConfigValidation` in `hostfs_symlink_test.go` style (pattern: `TestMountSymlinkModeConfigValidation`, line 33): `WorkspaceMetadata` without `WorkspacePath`; with `WorkspaceMetaDir`; with a file bind source; `HostIdentity` with `User`.
- New `TestOpenMountsMetadataConflictValidation` (pattern: `TestOpenMountsSymlinkModeConflictValidation`, line 98): two mounts of one host dir with different metadata; nested host paths with different metadata; same mode on both is accepted and shares one workspace.
- New `TestOpenMountsPassesMetadataToHostfs` (`//go:build linux`): `openMounts` with `metadata=host`; `sb.mounts[i].workspace.HostMetadata()` is true; default mount false.
- New `TestMetadataHostWorksUnderHostLockdown` (`//go:build linux`) in `hostfs_lockdown_linux_test.go` or next to `TestSymlinkContainedWorksUnderHostLockdown` (`hostfs_symlink_test.go:170`, same child-process pattern with `applyHostfsTestLockdownOpts(sb.lockdownOptions())`): under lockdown, `WriteFile 0o664`, `MkdirAll 0o775`, `Chmod 0o600`, `Chown(own uid, own gid)`, `Symlink("/etc/hostname", "abs")`, rename a directory, `Chtimes`; assert host modes from the parent process after the child exits. This proves no call is killed by seccomp.
- New `TestEmbedderRulesKeepHostMetadataCalls` (`//go:build linux`, in `syscallfilter_hostfs_linux_test.go`, pattern at 40-50): `config.Rules(config.Options{HostFS: config.HostFSReadWrite, ...})` has `SYS_FCHMOD`, `SYS_FCHOWNAT`, `SYS_MKDIRAT`, `SYS_SYMLINKAT`, `SYS_FGETXATTR`; merged with `embedderRules(Config{}, true, false)` has `SYS_UTIMENSAT` and `SYS_OPENAT2`; and `SYS_FCHMODAT2` is absent (guards the decision in 3.7).
- New `TestHostIdentityUser` (`identity_test.go`): `hostExecUser` with passwd containing the uid gives that home; without, `/`; groups deduplicated. `guestUser` with `HostIdentity` gives creds with the captured ids (inject `s.hostIdent` directly).
- New `TestHostMetadataWarning`: a `Sandbox` with a `metadata=host` mount and resolved user uid 1234 (not 0, not host) writes the warning to `Config.Warnings`; uid 0 and host uid write nothing.

### 7.3 pkg/rungvx tests

- `run_flags_test.go`: `--user=host` sets `HostIdentity` and leaves `User` empty; `--user=host:host` sets `User` (not the keyword); `--mount type=bind,src=DIR,dst=/p,metadata=host` reaches `cfg.Mounts[0].Metadata` on Linux. Pattern: the existing mount flag tests near `TestRunFlagsOverlayMount` (line ~240).

### 7.4 End-to-end matrix (Linux test host)

Add to the `eval` branch only (not the feature branch), as a new section of `eval/phase1-perms.sh` or a new `eval/phase1b-passthrough.sh` following the same safety rules (`SAFE_TMP`, `NO_WRITE_PREFIX`, `assert_safe`, cleanup trap, `</dev/null` for rungvx). Use a scratch subdirectory `$D` of the group directory from `site.env` (setgid, group `$GROUP_NAME`). Paths below are generic (`/storage/...` is the group tree, `/projects/...` the link farm).

Runs, each as one rungvx invocation per row group:
- R1: `--mount type=bind,src=$D,dst=/w,metadata=host` (guest root).
- R2: same plus `--user=host`.
- R3: default mode (`--mount type=bind,src=$D,dst=/w`) as the control (should reproduce the measured 0600/0700 behaviour).
- R4: `--mount ...,metadata=host,readonly` with `--user=host` against the read-only probe dir.
- Host shell umask for the runs: 022 (forces the fixup path); repeat R2 once with 002.

Guest commands (`sh -c`, guest umask set with `umask 002` first) and host checks (`stat -c '%a %U:%G %n'` after the run):

| # | Guest action | Expect R1 (root) | Expect R2 (host id) | Host check |
|---|---|---|---|---|
| E1 | `touch /w/f` | ok | ok | `664 <user>:<group>` (group from setgid dir) |
| E2 | `mkdir /w/d` | ok | ok | `2775 <user>:<group>` |
| E3 | `install -m 4755 /bin/true /w/x` | ok | ok | `755` (no suid) |
| E4 | `chmod 600 /w/f` | ok | ok | `600` |
| E5 | `chgrp <primary group> /w/f` | ok | ok | group changed |
| E6 | `chgrp <non-member gid> /w/f` | `EPERM` | `EPERM` | unchanged |
| E7 | `chown 0 /w/f` | `EPERM` | `EPERM` | unchanged |
| E8 | `chown <host uid> /w/f` | ok | ok | unchanged owner |
| E9 | `ln -s /projects/x /w/l; ln -s ../f /w/r` | ok | ok | `readlink` shows targets verbatim |
| E10 | `touch` an existing group-writable file owned by another member (prepared on host if one exists in the group tree, else skip) | ok | ok | mtime changed |
| E11 | `ls -l` a group-only readable file under the RO probe dir (R4) | ok | ok | no write; guest sees real `uid:gid` |
| E12 | `cat` that file as `--user=1234` (R4 variant) | `EACCES` + warning line on stderr | n/a | warning printed once |
| E13 | `git init /w/repo && git -C /w/repo status` | "dubious ownership" error expected | ok | documents why `--user=host` is recommended |
| E14 | `python3 -m venv /w/venv` (if the image has python) | ok | ok | `/w/venv/bin/python` is an absolute host symlink |
| E15 | after all runs: `find $D -name '.gvx_meta*'` | none | none | none in R1/R2/R4; present in R3 |

Record the outputs with the commit hash header, as the other phases do.

---

## 8. Patch size and risk

Estimate (inference):

| Area | Production lines | Test lines |
|---|---|---|
| hostfs: hostInfo uid/gid + autogen | ~15 (+ autogen ~10) | ~25 |
| hostfs: option, lifecycle, volatile guards, hostAttr | ~120 | ~200 |
| hostfs: create paths, fixup, special nodes, tmpfile | ~150 | ~250 |
| hostfs: host calls (linux/other/counting) | ~140 | (covered) |
| hostfs: setAttr, setStat, timestamps, xattrs, symlink, rename/link skips | ~180 | ~350 |
| hostfs: restore | ~50 | ~120 |
| pkg/gvx: types, parsing, validation, plumbing, identity, warning, cp split | ~220 | ~300 |
| pkg/rungvx: flag handling, help | ~20 | ~40 |
| docs (`docs/components/hostfs.md` new subsection, CLI doc row) | ~60 | |
| Optional C9 ACL-aware check | ~80 | ~80 |
| **Total** | **~900-1000** | **~1300-1400** |

Riskiest parts:
1. **`withMetaExclusiveLocked` and the other "lock may be nil" sites** (3.2). Missing one makes renames and links fail with `os.ErrClosed`. Mitigation: test 1 exercises every mutation; grep for `metaLock.Load()` and `single` guards during review.
2. **`effectiveAttr` switch** (3.4). Every lookup goes through it; a mistake changes the type or mode of every entry. Mitigation: the switch is a single early return; default-mode tests must stay green unchanged.
3. **Rename paths without demotion** (3.8). The functions are long and lock-heavy; a skipped branch can leave the name cache (`addDirNameLocked`, `setAlt`) inconsistent. Mitigation: only remove the demotion calls; keep every cache update; tests 15 and existing rename tests in host mode via a table option.
4. **Create fixup and set-id stripping** (3.6). Interplay of host umask, setgid parents, default ACLs and NFS. Mitigation: tests 4-6 and E1-E3 with umask 022 and 002.
5. **Restore** (3.12). Reseeding special nodes and the new savable fields. Mitigation: tests 22, plus one manual checkpoint/restore on the test host.
6. **Identity** (3.5): wrong group list or HOME breaks guest tools. Mitigation: E13 and the identity unit tests.

Suggested commits (each builds and passes its own tests; each is reviewable alone):
- C1 `hostfs: record host uid and gid in hostInfo` (3.3, test 23). No behaviour change.
- C2 `hostfs: add Metadata option and host metadata lifecycle` (3.1, 3.2, 3.4, 3.14; tests 1-3, 19, 20). Read-only host mode is complete here.
- C3 `hostfs: create files and directories with guest modes in host metadata mode` (3.6 incl. special nodes, tmpfile, new host calls `mkdirPermAt`, `fchmodFile`, `hasDefaultACL`; tests 4-6, 17, 21).
- C4 `hostfs: pass chmod, chgrp and times through in host metadata mode` (3.7, 3.10, 3.11; tests 7-13, 18).
- C5 `hostfs: create host symlinks and skip demotion in host metadata mode` (3.8, 3.15 links; tests 14-16).
- C6 `hostfs: restore host metadata mode workspaces` (3.12; test 22).
- C7 `gvx: plumb metadata=host through mounts and validation` (4.1-4.3, 7.2 parsing/validation/lockdown/seccomp tests).
- C8 `gvx, rungvx: run the guest as the host user with --user=host` (3.5, 4.4, identity and warning tests, 7.3).
- C9 (optional) `hostfs: honour host POSIX access ACLs in host metadata mode` (3.13).
- C10 `docs: document host metadata mode`.
- On `eval` only: the e2e phase script (7.4).

---

## 9. Out of scope

- `O_PATH` directory pins (traversal of execute-only directories), see 3.13.
- POSIX ACL get/set passthrough (`system.posix_acl_*`); only the optional read-side check (C9).
- Single-file bind mounts and `DriverHostfs` named volumes in host mode.
- Live bind attach (`rungvx mount add`) and rpcfs.
- macOS and Windows.
- `hostfs-create-lookup` (drop the redundant lookup before `O_CREAT|O_EXCL`): independent; it will touch `createTargetLocked` in the same region as C3, so rebase whichever lands second.

---

## 10. Open questions for the owner

1. Should `metadata=host` imply `symlinks=host` once the sibling patch lands, or require it explicitly? Spec: accept only empty or `host` for `symlinks=` with `metadata=host`; implying it is a one-line change.
2. set-id policy: silently strip `S_ISUID` (and `S_ISGID` on files), return `EPERM`, or allow when an extra option (`suid=allow`) is set?
3. `-v` syntax: extend `src:dst:ro,metadata=host` (spec) or keep `-v` Docker-only as the sibling spec does for `symlinks=` and require `--mount`?
4. ACLs: ship C9 (Sentry honours host access ACLs on the deny path) in this branch, or later? Pass `setfacl` through?
5. Reject nested mounts with different metadata modes (spec), or allow them with a warning?
6. Single-file bind mounts in host mode (real chmod and owner on one bound file): needed?
7. Guest-created escaping relative symlinks and absolute symlinks: create verbatim (spec, needed for `venv` and host-write semantics) or apply the `contained` creation rule and return `EPERM` for the rest (safer, breaks `venv`)?
8. Should `metadata=host` change the default guest identity to `--user=host`? Spec: no, warn instead.
9. Keep `.gvx_meta*` names reserved and hidden in host mode (spec), or expose them as ordinary files?

## Owner decisions (2026-12-06)

- Option name: `metadata=host`.
- `metadata=host` does not imply `symlinks=host`; both are set explicitly.
- Guest identity: add `--user=host` (`Config.HostIdentity`) as an opt-in; the default stays unchanged, with the warning as specified.
- Set-id bits: strip silently, except setgid on directories.
- `-v` shorthand is not extended; `--mount` only.
- Guest symlinks in this mode are created on the host verbatim, absolute ones included.
- Out of scope for now: ACL-aware checks and `setfacl` passthrough, single-file bind mounts, non-Linux hosts.
- Nested mounts with different metadata modes: reject (simplest to reason about; revisit if needed).
- `.gvx_meta*` names stay reserved and hidden.
- Order of work: last, after hostfs-absolute-symlinks and hostfs-create-lookup.
