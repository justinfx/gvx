// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package hostfs

import (
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"time"

	"z.gfire.dev/gvx/pkg/abi/linux"
)

// MetadataMode selects where hostfs keeps POSIX metadata of a directory
// workspace.
type MetadataMode string

const (
	// MetadataVirtual keeps guest modes, owners and symbolic links in
	// .gvx_meta. Host files stay owner-only. It is the default when Metadata is
	// empty.
	MetadataVirtual MetadataMode = "virtual"

	// MetadataHost keeps the metadata on the host. A guest write behaves like a
	// write by the host user, and stat reports the real host owner, group and
	// mode. No .gvx_meta file is created, read or written. Sockets and FIFOs
	// keep an in-memory placeholder record. Linux hosts only.
	MetadataHost MetadataMode = "host"
)

// parseMetadataMode validates mode. An empty mode selects MetadataVirtual.
func parseMetadataMode(mode MetadataMode) (MetadataMode, error) {
	switch mode {
	case "", MetadataVirtual:
		return MetadataVirtual, nil
	case MetadataHost:
		return MetadataHost, nil
	default:
		return "", fmt.Errorf("hostfs: unsupported Metadata %q (want %q or %q)", mode, MetadataVirtual, MetadataHost)
	}
}

// validateMetadataOptions checks the options that combine with Metadata. It
// reports single for a single-file workspace.
func validateMetadataOptions(opts workspaceOptions, single bool) error {
	mode, err := parseMetadataMode(opts.metadata)
	if err != nil {
		return err
	}
	if mode != MetadataHost {
		return nil
	}
	if runtime.GOOS != "linux" {
		return fmt.Errorf("hostfs: Metadata %q is supported on Linux hosts only", MetadataHost)
	}
	if single {
		return fmt.Errorf("hostfs: Metadata %q is unsupported for single-file mounts", MetadataHost)
	}
	if opts.metaDir != "" {
		return fmt.Errorf("hostfs: MetaDir has no use with Metadata %q", MetadataHost)
	}
	if opts.symlinkMode != "" && opts.symlinkMode != SymlinkHost {
		return fmt.Errorf("hostfs: SymlinkMode %q cannot be combined with Metadata %q (want empty or %q)", opts.symlinkMode, MetadataHost, SymlinkHost)
	}
	return nil
}

// HostMetadata reports whether the workspace keeps its metadata on the host.
func (w *Workspace) HostMetadata() bool {
	return w.hostMeta
}

// volatileMeta reports that the metadata table lives in memory only: it is
// never read from or written to .gvx_meta.
func (w *Workspace) volatileMeta() bool {
	return w.single != "" || w.hostMeta
}

// hostAttr is the attribute of a host entry in host metadata mode: the host
// mode, owner and group. A record exists only for a socket or FIFO placeholder
// and gives the file type and nothing else.
func (w *Workspace) hostAttr(rel string, info hostInfo) POSIXAttr {
	typ := uint32(linux.S_IFREG)
	if info.kind == hostKindDir {
		typ = linux.S_IFDIR
	}
	a := POSIXAttr{Mode: typ | info.perm&0o7777, UID: info.uid, GID: info.gid}
	if info.kind == hostKindRegular && info.size == 0 && w.meta.size() > 0 {
		if r := w.meta.get(w.keyOf(rel, info)); r != nil {
			if st := placeholderType(info, r.attr); st != 0 {
				a.Mode = st | info.perm&0o7777
			}
		}
	}
	return a
}

// hostCreateMode returns the mode that a guest create asks for on the host.
// The Sentry already applied the guest umask. hostfs never sets the
// set-user-ID bit, nor the set-group-ID bit on a non-directory.
func hostCreateMode(mode uint32, dir bool) uint32 {
	m := mode & 0o7777 &^ linux.S_ISUID
	if !dir {
		m &^= linux.S_ISGID
	}
	return m
}

// fixHostFileMode gives the file f that this workspace just created the mode
// want. The host kernel applied its own umask on create, which may have
// removed bits that the guest wants. A directory with a default ACL keeps the
// mode that the kernel derived from the ACL, because a chmod would replace the
// ACL mask. dir is the directory that holds f. It returns the new metadata of
// f.
func (w *Workspace) fixHostFileMode(f *os.File, dir hostDirHandle, info hostInfo, want uint32) (hostInfo, error) {
	if info.perm&0o7777 == want || w.host.hasDefaultACL(dir) {
		return info, nil
	}
	if err := w.host.fchmodFile(f, want); err != nil {
		return info, err
	}
	return w.host.fstat(f)
}

// mkdirHostLocked creates the directory leaf in the pinned directory pin with
// the mode want. The directory starts with owner access, so that hostfs can
// open it for the fixup and for its own pin, and gets the exact mode when the
// host umask changed it. Callers hold w.mu.
func (w *Workspace) mkdirHostLocked(pin *dirPin, leaf string, want uint32) error {
	if err := w.host.mkdirPermAt(pin.h, leaf, want&0o1777|0o700); err != nil {
		return err
	}
	info, err := w.host.lstatAt(pin.h, leaf)
	if err != nil {
		_ = w.host.rmdirAt(pin.h, leaf)
		return err
	}
	if info.perm&0o7777 == want {
		return nil
	}
	if want&0o700 == 0o700 && w.host.hasDefaultACL(pin.h) {
		return nil
	}
	d, _, err := w.host.openDirAt(pin.h, leaf)
	if err == nil {
		err = w.host.chmodDirFD(d, want)
		if cerr := w.host.closeDir(d); err == nil {
			err = cerr
		}
	}
	if err != nil {
		_ = w.host.rmdirAt(pin.h, leaf)
		return err
	}
	return nil
}

// isHostMetaPlaceholder reports whether mode names a file type that host
// metadata mode keeps as an in-memory placeholder: a socket or a FIFO.
func isHostMetaPlaceholder(mode uint32) bool {
	switch mode & linux.S_IFMT {
	case linux.S_IFSOCK, linux.S_IFIFO:
		return true
	}
	return false
}

// fixPlaceholderMode is fixHostFileMode for the placeholder at rel, which a
// path-based create made. It pins the parent directory to look for a default
// ACL.
func (w *Workspace) fixPlaceholderMode(f *os.File, rel string, info hostInfo, want uint32) (hostInfo, error) {
	if info.perm&0o7777 == want {
		return info, nil
	}
	pin, err := w.parentPinLocked(rel)
	if err != nil {
		return info, err
	}
	defer w.releasePin(pin)
	return w.fixHostFileMode(f, pin.h, info, want)
}

// tmpInfoLocked reads the metadata of the new temporary file f. In host
// metadata mode it first gives the file the mode that the guest asked for.
func (w *Workspace) tmpInfoLocked(f *os.File, perm uint32) (hostInfo, error) {
	if w.hostMeta {
		if err := w.host.fchmodFile(f, hostCreateMode(perm, false)); err != nil {
			return hostInfo{}, err
		}
	}
	return w.host.fstat(f)
}

// hostChmodMode returns the mode that a guest chmod sets on the host. It
// strips the set-user-ID bit always, and the set-group-ID bit on a
// non-directory, as hostCreateMode does.
func hostChmodMode(mode uint32, dir bool) uint32 {
	return hostCreateMode(mode, dir)
}

// hostTime is one time argument of utimensat: unset, now, or a time.
type hostTime struct {
	set, now bool
	t        time.Time
}

// hostTimeOf converts the time of a SetStat call. A nil time is unset.
func hostTimeOf(t *time.Time, now bool) hostTime {
	switch {
	case t == nil:
		return hostTime{}
	case now:
		return hostTime{set: true, now: true}
	}
	return hostTime{set: true, t: *t}
}

// chtimesHost sets the host times of rel in host metadata mode. UTIME_NOW
// reaches the host as such, because the host asks for ownership to set an
// explicit time and only for write access to set the current time.
func (w *Workspace) chtimesHost(rel string, at, mt hostTime) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.checkWritableLocked(rel); err != nil {
		return err
	}
	if _, err := w.lookupLocked(rel); err != nil {
		return err
	}
	if rel == "." {
		return w.host.utimensAt(w.rootPin.h, ".", at, mt)
	}
	parent, name := splitParent(rel)
	leaf, err := w.hostLeaf(parent, name)
	if err != nil {
		return err
	}
	pin, err := w.parentPinLocked(rel)
	if err != nil {
		return err
	}
	defer w.releasePin(pin)
	return w.host.utimensAt(pin.h, leaf, at, mt)
}

// setAttrHostLocked is setAttr for host metadata mode. The owner never
// changes: a request for another owner fails with EPERM before any host call.
// The group goes to the host, whose kernel allows it only for a member of the
// group. The mode goes to the host without the set-user-ID bit. h is the open
// handle of a file description, or nil. Callers hold w.mu for writing.
func (w *Workspace) setAttrHostLocked(rel string, e entry, mode, uid, gid *uint32, h *hostHandle) error {
	if e.virtual {
		return errNotPermitted
	}
	if uid != nil && *uid != e.info.uid {
		return errNotPermitted
	}
	if uid != nil || gid != nil {
		g := -1
		if gid != nil && *gid != e.info.gid {
			g = int(*gid)
		}
		if err := w.chownHostLocked(rel, e, -1, g, h); err != nil {
			return err
		}
	}
	if mode != nil && !e.isSymlink() {
		if err := w.chmodHostLocked(rel, e, hostChmodMode(*mode, e.isDir()), h); err != nil {
			return err
		}
	}
	return nil
}

// chownHostLocked changes the owner and group of the entry rel on the host.
func (w *Workspace) chownHostLocked(rel string, e entry, uid, gid int, h *hostHandle) error {
	switch {
	case h != nil:
		f, err := h.acquire()
		if err != nil {
			return err
		}
		defer h.release()
		return w.host.fchownFile(f, uid, gid)
	case e.isDir():
		pin, err := w.acquirePin(rel)
		if err != nil {
			return err
		}
		defer w.releasePin(pin)
		return w.host.chownDirFD(pin.h, uid, gid)
	}
	pin, leaf, err := w.childPinLocked(rel)
	if err != nil {
		return err
	}
	defer w.releasePin(pin)
	return w.host.chownChildAt(pin.h, leaf, uid, gid)
}

// chmodHostLocked changes the mode of the entry rel on the host.
func (w *Workspace) chmodHostLocked(rel string, e entry, mode uint32, h *hostHandle) error {
	switch {
	case h != nil:
		f, err := h.acquire()
		if err != nil {
			return err
		}
		defer h.release()
		return w.host.fchmodFile(f, mode)
	case e.isDir():
		pin, err := w.acquirePin(rel)
		if err != nil {
			return err
		}
		defer w.releasePin(pin)
		return w.host.chmodDirFD(pin.h, mode)
	}
	pin, leaf, err := w.childPinLocked(rel)
	if err != nil {
		return err
	}
	defer w.releasePin(pin)
	return w.host.chmodChildAt(pin.h, leaf, false, mode)
}

// childPinLocked returns the pinned directory that holds the non-directory
// entry rel and the stored name of the entry. The caller releases the pin.
func (w *Workspace) childPinLocked(rel string) (*dirPin, string, error) {
	parent, name := splitParent(rel)
	leaf, err := w.hostLeaf(parent, name)
	if err != nil {
		return nil, "", err
	}
	pin, err := w.parentPinLocked(rel)
	if err != nil {
		return nil, "", err
	}
	return pin, leaf, nil
}

// setAttrHandle applies a mode or group change through the open handle h of a
// file that has no name any more, then updates the snapshot of ino that the
// open files see.
func (w *Workspace) setAttrHandle(ino *inode, mode, uid, gid *uint32, h *hostHandle) error {
	if h == nil {
		return fs.ErrNotExist
	}
	info, err := h.fstat(w.host)
	if err != nil {
		return err
	}
	e := entry{attr: ino.snapshot().attr, info: info}
	if uid != nil && *uid != info.uid {
		return errNotPermitted
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return os.ErrClosed
	}
	if err := w.setAttrHostLocked("", e, mode, uid, gid, h); err != nil {
		return err
	}
	if info, err = h.fstat(w.host); err != nil {
		return err
	}
	ino.attrMu.Lock()
	defer ino.attrMu.Unlock()
	a := &ino.cur.attr
	a.Mode = a.Mode&linux.S_IFMT | info.perm&0o7777
	a.UID, a.GID = info.uid, info.gid
	a.Ctime = info.ctime.UnixNano()
	return nil
}

// reseedSpecial records again the socket or FIFO placeholder at rel, which a
// restored inode names with the saved attribute attr. Host metadata mode keeps
// these records in memory only, so a new process has none. The placeholder must
// still be an empty regular file.
func (w *Workspace) reseedSpecial(rel string, attr POSIXAttr) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	e, err := w.lookupLocked(rel)
	if err != nil {
		return err
	}
	if e.virtual || e.info.kind != hostKindRegular || e.info.size != 0 {
		return fmt.Errorf("%q is not an empty placeholder file: %w", rel, fs.ErrInvalid)
	}
	w.putRec(e.key, POSIXAttr{
		Mode: specialFileType(attr.Mode) | e.info.perm&0o7777,
		Rdev: attr.Rdev,
	}, rel)
	return nil
}
