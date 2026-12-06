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

//go:build linux

package hostfs

import (
	"bytes"
	goContext "context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"z.gfire.dev/gvx/internal/xsys/unix"
	"z.gfire.dev/gvx/pkg/abi/linux"
	gvcontext "z.gfire.dev/gvx/pkg/context"
	"z.gfire.dev/gvx/pkg/errors/linuxerr"
	"z.gfire.dev/gvx/pkg/fspath"
	"z.gfire.dev/gvx/pkg/sentry/checkpoint"
	"z.gfire.dev/gvx/pkg/sentry/kernel/auth"
	"z.gfire.dev/gvx/pkg/sentry/vfs"
	"z.gfire.dev/gvx/pkg/state"
)

// openLogHost records the names that the workspace opens through a pinned
// directory.
type openLogHost struct {
	hostBackend
	mu    sync.Mutex
	names []string
}

func (h *openLogHost) openChildAt(dir hostDirHandle, name string, flags int, perm os.FileMode) (*os.File, error) {
	h.mu.Lock()
	h.names = append(h.names, name)
	h.mu.Unlock()
	return h.hostBackend.openChildAt(dir, name, flags, perm)
}

func (h *openLogHost) opened(prefix string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, n := range h.names {
		if strings.HasPrefix(n, prefix) {
			return true
		}
	}
	return false
}

// newHostMetaEnv mounts a fresh temporary directory in host metadata mode.
func newHostMetaEnv(t *testing.T, readOnly bool, setup func(dir string)) *env {
	e, _ := newHostMetaLogEnv(t, readOnly, setup)
	return e
}

func newHostMetaLogEnv(t *testing.T, readOnly bool, setup func(dir string)) (*env, *openLogHost) {
	t.Helper()
	dir := resolvedTempDir(t)
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if setup != nil {
		setup(dir)
	}
	lh := &openLogHost{}
	ws, err := openWorkspace(dir, readOnly, workspaceOptions{
		coalesce:   defaultCoalesceWindow,
		metadata:   MetadataHost,
		noOrphanGC: true,
		wrapHost: func(b hostBackend) hostBackend {
			lh.hostBackend = b
			return lh
		},
	})
	if err != nil {
		t.Fatalf("openWorkspace: %v", err)
	}
	e := mountEnv(t, ws, dir)
	var once sync.Once
	t.Cleanup(func() {
		once.Do(func() {
			e.root.DecRef(e.ctx)
			if err := ws.Close(); err != nil {
				t.Errorf("Workspace.Close: %v", err)
			}
		})
	})
	return e, lh
}

func hostStat(t *testing.T, p string) *syscall.Stat_t {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t)
}

func TestHostMetaOpenWritesNoMeta(t *testing.T) {
	e, lh := newHostMetaLogEnv(t, false, nil)
	e.writeFile("f", []byte("x"))
	e.mustMkdir("d")
	if err := e.setStat("f", linux.Statx{Mask: linux.STATX_MODE, Mode: 0o600}); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if err := e.vfsObj.SymlinkAt(e.ctx, e.creds, e.pop("l"), "f"); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := e.link("f", "g"); err != nil {
		t.Fatalf("link: %v", err)
	}
	if err := e.rename("g", "d/g"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := e.rename("d", "d2"); err != nil {
		t.Fatalf("rename dir: %v", err)
	}
	if err := e.unlink("d2/g"); err != nil {
		t.Fatalf("unlink: %v", err)
	}
	if err := e.ws.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if err := e.ws.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	e.done = true
	assertNoMetaFilesInDir(t, e.dir)
	for _, n := range []string{MetaFileName, MetaLockFileName} {
		if lh.opened(n) {
			t.Errorf("workspace opened %s", n)
		}
	}
}

func TestHostMetaRejectsCombinations(t *testing.T) {
	dir := resolvedTempDir(t)
	file := filepath.Join(dir, "single")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	other := resolvedTempDir(t)
	for _, tc := range []struct {
		name string
		path string
		opts workspaceOptions
		want string
	}{
		{"single file", file, workspaceOptions{}, "single-file"},
		{"meta dir", dir, workspaceOptions{metaDir: other}, "MetaDir"},
		{"contained", dir, workspaceOptions{symlinkMode: SymlinkContained}, "SymlinkMode"},
		{"virtual", dir, workspaceOptions{symlinkMode: SymlinkVirtual}, "SymlinkMode"},
		{"bad mode", dir, workspaceOptions{metadata: "bogus"}, "Metadata"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.opts.metadata == "" {
				tc.opts.metadata = MetadataHost
			}
			ws, err := openWorkspace(tc.path, false, tc.opts)
			if err == nil {
				_ = ws.Close()
				t.Fatal("openWorkspace succeeded")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err, tc.want)
			}
		})
	}
	ws, err := openWorkspace(dir, false, workspaceOptions{metadata: MetadataHost, symlinkMode: SymlinkHost})
	if err != nil {
		t.Fatalf("host metadata with SymlinkHost: %v", err)
	}
	if !ws.HostMetadata() {
		t.Error("HostMetadata() = false")
	}
	_ = ws.Close()
}

func TestHostMetaStatReportsHostOwner(t *testing.T) {
	e := newHostMetaEnv(t, false, func(dir string) {
		if err := os.WriteFile(dir+"/f", []byte("x"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir+"/f", 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dir+"/d", 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir+"/d", 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("f", dir+"/l"); err != nil {
			t.Fatal(err)
		}
	})
	for _, tc := range []struct {
		name string
		mode uint32
	}{{"f", 0o640}, {"d", 0o750}, {"l", 0o777}} {
		st, err := e.lstat(tc.name)
		if err != nil {
			t.Fatalf("lstat %s: %v", tc.name, err)
		}
		hs := hostStat(t, e.host(tc.name))
		if st.UID != hs.Uid || st.GID != hs.Gid {
			t.Errorf("%s owner = %d:%d, want %d:%d", tc.name, st.UID, st.GID, hs.Uid, hs.Gid)
		}
		if st.UID != uint32(os.Getuid()) {
			t.Errorf("%s uid = %d, want %d", tc.name, st.UID, os.Getuid())
		}
		if uint32(st.Mode)&0o7777 != tc.mode {
			t.Errorf("%s mode = %o, want %o", tc.name, uint32(st.Mode)&0o7777, tc.mode)
		}
	}
}

func TestHostMetaReadOnly(t *testing.T) {
	e, lh := newHostMetaLogEnv(t, true, func(dir string) {
		if err := os.WriteFile(dir+"/f", []byte("x"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir+"/f", 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir+"/"+MetaLockFileName, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	})
	st, err := e.lstat("f")
	if err != nil {
		t.Fatal(err)
	}
	if st.UID != uint32(os.Getuid()) || uint32(st.Mode)&0o7777 != 0o640 {
		t.Errorf("lstat = uid %d mode %o", st.UID, uint32(st.Mode)&0o7777)
	}
	wantErrno(t, "chmod", e.setStat("f", linux.Statx{Mask: linux.STATX_MODE, Mode: 0o600}), linuxerr.EROFS)
	wantErrno(t, "mkdir", e.mkdir("d"), linuxerr.EROFS)
	wantErrno(t, "symlink", e.vfsObj.SymlinkAt(e.ctx, e.creds, e.pop("l"), "f"), linuxerr.EROFS)
	wantErrno(t, "utimes", e.setStat("f", linux.Statx{Mask: linux.STATX_MTIME, Mtime: linux.NsecToStatxTimestamp(1e9)}), linuxerr.EROFS)
	if hs := hostStat(t, e.host("f")); hs.Mode&0o7777 != 0o640 {
		t.Errorf("host mode = %o, want 640", hs.Mode&0o7777)
	}
	if lh.opened(MetaLockFileName) || lh.opened(MetaFileName) {
		t.Error("read-only host metadata workspace opened .gvx_meta files")
	}
}

func TestHostMetaIgnoresExistingJournal(t *testing.T) {
	dir := resolvedTempDir(t)
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ws, err := openWorkspace(dir, false, workspaceOptions{coalesce: defaultCoalesceWindow, noOrphanGC: true})
	if err != nil {
		t.Fatal(err)
	}
	e := mountEnv(t, ws, dir)
	e.writeFile("f", []byte("x"))
	if err := e.setStat("f", linux.Statx{Mask: linux.STATX_MODE, Mode: 0o777}); err != nil {
		t.Fatal(err)
	}
	e.root.DecRef(e.ctx)
	if err := ws.Close(); err != nil {
		t.Fatal(err)
	}
	e.done = true
	before, err := os.ReadFile(dir + "/" + MetaFileName)
	if err != nil {
		t.Fatalf("default mode wrote no journal: %v", err)
	}
	if hs := hostStat(t, dir+"/f"); hs.Mode&0o7777 != 0o600 {
		t.Fatalf("host mode = %o, want 600", hs.Mode&0o7777)
	}

	ws2, err := openWorkspace(dir, false, workspaceOptions{coalesce: defaultCoalesceWindow, metadata: MetadataHost, noOrphanGC: true})
	if err != nil {
		t.Fatal(err)
	}
	e2 := mountEnv(t, ws2, dir)
	st, err := e2.lstat("f")
	if err != nil {
		t.Fatal(err)
	}
	if got := uint32(st.Mode) & 0o7777; got != 0o600 {
		t.Errorf("mode = %o, want the host mode 600", got)
	}
	e2.root.DecRef(e2.ctx)
	if err := ws2.Close(); err != nil {
		t.Fatal(err)
	}
	e2.done = true
	after, err := os.ReadFile(dir + "/" + MetaFileName)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error(".gvx_meta changed under host metadata mode")
	}
}

// newHostMetaCountEnv is newHostMetaEnv with a counting host.
func newHostMetaCountEnv(t *testing.T, setup func(dir string)) (*env, *countingHost) {
	t.Helper()
	dir := resolvedTempDir(t)
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if setup != nil {
		setup(dir)
	}
	ch := &countingHost{}
	ws, err := openWorkspace(dir, false, workspaceOptions{
		coalesce:   defaultCoalesceWindow,
		metadata:   MetadataHost,
		noOrphanGC: true,
		wrapHost: func(b hostBackend) hostBackend {
			ch.hostBackend = b
			return ch
		},
	})
	if err != nil {
		t.Fatalf("openWorkspace: %v", err)
	}
	e := mountEnv(t, ws, dir)
	t.Cleanup(func() {
		if e.done {
			return
		}
		e.root.DecRef(e.ctx)
		if err := ws.Close(); err != nil {
			t.Errorf("Workspace.Close: %v", err)
		}
	})
	return e, ch
}

// setUmask sets the umask of the test process and restores it at the end.
// Tests that use it must not run in parallel.
func setUmask(t *testing.T, m int) {
	t.Helper()
	old := syscall.Umask(m)
	t.Cleanup(func() { syscall.Umask(old) })
}

func hostPerm(t *testing.T, p string) uint32 {
	t.Helper()
	return uint32(hostStat(t, p).Mode) & 0o7777
}

func TestHostMetaCreateUsesGuestMode(t *testing.T) {
	for _, tc := range []struct {
		umask     int
		wantFixup int
	}{{0o022, 1}, {0o002, 0}} {
		e, ch := newHostMetaCountEnv(t, nil)
		setUmask(t, tc.umask)
		fd, err := e.open("f", linux.O_CREAT|linux.O_EXCL|linux.O_RDWR, 0o664)
		if err != nil {
			t.Fatalf("umask %o: create: %v", tc.umask, err)
		}
		fd.DecRef(e.ctx)
		if got := ch.Got("fchmodFile"); got != tc.wantFixup {
			t.Errorf("umask %o: fchmodFile calls = %d, want %d", tc.umask, got, tc.wantFixup)
		}
		if got := hostPerm(t, e.host("f")); got != 0o664 {
			t.Errorf("umask %o: file mode = %o, want 664", tc.umask, got)
		}
		if err := e.vfsObj.MkdirAt(e.ctx, e.creds, e.pop("d"), &vfs.MkdirOptions{Mode: 0o775}); err != nil {
			t.Fatal(err)
		}
		if got := hostPerm(t, e.host("d")); got != 0o775 {
			t.Errorf("umask %o: dir mode = %o, want 775", tc.umask, got)
		}
		if err := e.vfsObj.MknodAt(e.ctx, e.creds, e.pop("p"), &vfs.MknodOptions{Mode: linux.S_IFIFO | 0o660}); err != nil {
			t.Fatal(err)
		}
		if got := hostPerm(t, e.host("p")); got != 0o660 {
			t.Errorf("umask %o: placeholder mode = %o, want 660", tc.umask, got)
		}
		st, err := e.lstat("p")
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode&linux.S_IFMT != linux.S_IFIFO || st.Mode&0o7777 != 0o660 {
			t.Errorf("umask %o: guest stat of the FIFO = %o", tc.umask, st.Mode)
		}
		if st.UID != uint32(os.Getuid()) {
			t.Errorf("umask %o: FIFO uid = %d, want %d", tc.umask, st.UID, os.Getuid())
		}
	}
}

func TestHostMetaCreateStripsSetID(t *testing.T) {
	e := newHostMetaEnv(t, false, nil)
	setUmask(t, 0)
	fd, err := e.open("x", linux.O_CREAT|linux.O_EXCL|linux.O_RDWR, 0o6755)
	if err != nil {
		t.Fatal(err)
	}
	fd.DecRef(e.ctx)
	if got := hostPerm(t, e.host("x")); got != 0o755 {
		t.Errorf("file mode = %o, want 755", got)
	}
	if err := e.vfsObj.MkdirAt(e.ctx, e.creds, e.pop("d"), &vfs.MkdirOptions{Mode: 0o6755}); err != nil {
		t.Fatal(err)
	}
	// mkdir(2) ignores S_ISGID in mode unless the parent is setgid, as on
	// Linux; chmod sets it on a directory.
	if got := hostPerm(t, e.host("d")); got != 0o755 {
		t.Errorf("dir mode = %o, want 755", got)
	}
	if err := e.vfsObj.SetStatAt(e.ctx, e.creds, e.pop("d"), &vfs.SetStatOptions{Stat: linux.Statx{Mask: linux.STATX_MODE, Mode: 0o6755}}); err != nil {
		t.Fatal(err)
	}
	if got := hostPerm(t, e.host("d")); got != 0o2755 {
		t.Errorf("dir mode after chmod 6755 = %o, want 2755", got)
	}
}

// setDefaultACL gives dir a default ACL that grants rwx to the owner and group
// and r-x to others. It skips the test when the volume refuses it.
func setDefaultACL(t *testing.T, dir string) {
	t.Helper()
	entry := func(tag, perm uint16) []byte {
		b := make([]byte, 8)
		binary.LittleEndian.PutUint16(b[0:], tag)
		binary.LittleEndian.PutUint16(b[2:], perm)
		binary.LittleEndian.PutUint32(b[4:], 0xffffffff)
		return b
	}
	blob := binary.LittleEndian.AppendUint32(nil, 2)
	blob = append(blob, entry(0x01, 7)...)
	blob = append(blob, entry(0x04, 7)...)
	blob = append(blob, entry(0x10, 7)...)
	blob = append(blob, entry(0x20, 5)...)
	if err := unix.Setxattr(dir, "system.posix_acl_default", blob, 0); err != nil {
		t.Skipf("default ACL not supported here: %v", err)
	}
}

func TestHostMetaCreateRespectsDefaultACL(t *testing.T) {
	e, ch := newHostMetaCountEnv(t, nil)
	setDefaultACL(t, e.dir)
	setUmask(t, 0o022)
	fd, err := e.open("f", linux.O_CREAT|linux.O_EXCL|linux.O_RDWR, 0o664)
	if err != nil {
		t.Fatal(err)
	}
	fd.DecRef(e.ctx)
	if got := ch.Got("fchmodFile"); got != 0 {
		t.Errorf("fchmodFile calls = %d, want 0 under a default ACL", got)
	}
	st, err := e.lstat("f")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := st.Mode&0o7777, hostPerm(t, e.host("f")); uint32(got) != want {
		t.Errorf("guest mode = %o, host mode = %o", got, want)
	}
}

func TestHostMetaSetgidDirInheritance(t *testing.T) {
	var g2 = -1
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range groups {
		if g != os.Getgid() {
			g2 = g
			break
		}
	}
	if g2 < 0 {
		t.Skip("the process has no second group")
	}
	e := newHostMetaEnv(t, false, func(dir string) {
		if err := os.Mkdir(dir+"/g", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(dir+"/g", -1, g2); err != nil {
			t.Skipf("chown to group %d: %v", g2, err)
		}
		// os.Chmod needs os.ModeSetgid; a numeric 0o2000 is not the setgid bit.
		if err := unix.Chmod(dir+"/g", 0o2775); err != nil {
			t.Fatal(err)
		}
	})
	setUmask(t, 0o022)
	if err := e.vfsObj.MkdirAt(e.ctx, e.creds, e.pop("g/sub"), &vfs.MkdirOptions{Mode: 0o2775}); err != nil {
		t.Fatal(err)
	}
	fd, err := e.open("g/f", linux.O_CREAT|linux.O_EXCL|linux.O_RDWR, 0o664)
	if err != nil {
		t.Fatal(err)
	}
	fd.DecRef(e.ctx)
	sub, f := hostStat(t, e.host("g/sub")), hostStat(t, e.host("g/f"))
	if int(sub.Gid) != g2 || sub.Mode&0o2000 == 0 {
		t.Errorf("sub: gid %d mode %o, want gid %d with setgid", sub.Gid, sub.Mode&0o7777, g2)
	}
	if int(f.Gid) != g2 || f.Mode&0o2000 != 0 || f.Mode&0o7777 != 0o664 {
		t.Errorf("f: gid %d mode %o, want gid %d mode 664", f.Gid, f.Mode&0o7777, g2)
	}
}

func TestHostMetaDevicesAndWhiteoutRefused(t *testing.T) {
	e := newHostMetaEnv(t, false, nil)
	e.writeFile("a", []byte("x"))
	wantErrno(t, "mknod char 1:3", e.vfsObj.MknodAt(e.ctx, e.creds, e.pop("c"), &vfs.MknodOptions{
		Mode: linux.S_IFCHR | 0o666, DevMajor: 1, DevMinor: 3,
	}), linuxerr.EPERM)
	wantErrno(t, "mknod block", e.vfsObj.MknodAt(e.ctx, e.creds, e.pop("b"), &vfs.MknodOptions{
		Mode: linux.S_IFBLK | 0o666, DevMajor: 7, DevMinor: 0,
	}), linuxerr.EPERM)
	err := e.vfsObj.RenameAt(e.ctx, e.creds, e.pop("a"), e.pop("b2"), &vfs.RenameOptions{Flags: linux.RENAME_WHITEOUT})
	wantErrno(t, "rename with whiteout", err, linuxerr.EPERM)
	for _, p := range []string{"c", "b", "b2"} {
		if _, err := os.Lstat(e.host(p)); err == nil {
			t.Errorf("%s exists on the host", p)
		}
	}
	if _, err := os.Lstat(e.host("a")); err != nil {
		t.Errorf("a vanished: %v", err)
	}
}

func TestHostMetaTmpfile(t *testing.T) {
	e := newHostMetaEnv(t, false, nil)
	setUmask(t, 0o022)
	fd, err := e.open(".", linux.O_TMPFILE|linux.O_DIRECTORY|linux.O_RDWR, 0o640)
	if err != nil {
		t.Fatalf("O_TMPFILE: %v", err)
	}
	defer fd.DecRef(e.ctx)
	st, err := fd.Stat(e.ctx, vfs.StatOptions{Mask: linux.STATX_BASIC_STATS})
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode&0o7777 != 0o640 || st.UID != uint32(os.Getuid()) {
		t.Errorf("tmpfile stat mode %o uid %d, want 640 uid %d", st.Mode&0o7777, st.UID, os.Getuid())
	}
	if err := e.linkFD(fd, "t"); err != nil {
		t.Fatalf("link: %v", err)
	}
	if got := hostPerm(t, e.host("t")); got != 0o640 {
		t.Errorf("host mode = %o, want 640", got)
	}
	if n := e.ws.meta.size(); n != 0 {
		t.Errorf("metadata table holds %d records, want 0", n)
	}
}

func (e *env) setStatAs(creds *auth.Credentials, p string, stat linux.Statx) error {
	return e.vfsObj.SetStatAt(e.ctx, creds, e.pop(p), &vfs.SetStatOptions{Stat: stat})
}

func modeStat(m uint32) linux.Statx {
	return linux.Statx{Mask: linux.STATX_MODE, Mode: uint16(m)}
}

func TestHostMetaChmodPassesThrough(t *testing.T) {
	e := newHostMetaEnv(t, false, nil)
	e.writeFile("f", []byte("x"))
	e.mustMkdir("d")
	for _, p := range []string{"f", "d"} {
		if err := e.setStat(p, modeStat(0o600)); err != nil {
			t.Fatalf("chmod %s: %v", p, err)
		}
		if got := hostPerm(t, e.host(p)); got != 0o600 {
			t.Errorf("%s host mode = %o, want 600", p, got)
		}
		if st := e.mustStat(p); st.Mode&0o7777 != 0o600 {
			t.Errorf("%s guest mode = %o, want 600", p, st.Mode&0o7777)
		}
	}
	// The mode of a directory without owner write access still lets the
	// directory be listed.
	before := hostPerm(t, e.dir)
	t.Cleanup(func() { _ = os.Chmod(e.dir, os.FileMode(before)) })
	if err := e.setStat(".", modeStat(0o750)); err != nil {
		t.Fatalf("chmod root: %v", err)
	}
	if got := hostPerm(t, e.dir); got != 0o750 {
		t.Errorf("root host mode = %o, want 750", got)
	}
}

func TestHostMetaChmodStripsSetuid(t *testing.T) {
	e := newHostMetaEnv(t, false, nil)
	e.writeFile("f", []byte("x"))
	e.mustMkdir("d")
	if err := e.setStat("f", modeStat(0o4755)); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if got := hostPerm(t, e.host("f")); got != 0o755 {
		t.Errorf("host mode = %o, want 755", got)
	}
	if st := e.mustStat("f"); st.Mode&0o7777 != 0o755 {
		t.Errorf("guest mode = %o, want 755", st.Mode&0o7777)
	}
	if err := e.setStat("d", modeStat(0o2755)); err != nil {
		t.Fatalf("chmod dir: %v", err)
	}
	if got := hostPerm(t, e.host("d")); got != 0o2755 {
		t.Errorf("dir host mode = %o, want 2755", got)
	}
}

func TestHostMetaChmodUnopenable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens every file")
	}
	e := newHostMetaEnv(t, false, nil)
	e.writeFile("f", []byte("x"))
	if err := os.Chmod(e.host("f"), 0); err != nil {
		t.Fatal(err)
	}
	wantErrno(t, "chmod of a file without owner access", e.setStat("f", modeStat(0o644)), linuxerr.EACCES)
	if err := os.Chmod(e.host("f"), 0o644); err != nil {
		t.Fatal(err)
	}
	fd := e.mustOpen("f", linux.O_RDONLY)
	defer fd.DecRef(e.ctx)
	for _, m := range []uint32{0, 0o644} {
		if err := fd.SetStat(e.ctx, vfs.SetStatOptions{Stat: modeStat(m)}); err != nil {
			t.Fatalf("fchmod %o: %v", m, err)
		}
		if got := hostPerm(t, e.host("f")); got != m {
			t.Errorf("host mode = %o, want %o", got, m)
		}
	}
}

func uidStat(uid uint32) linux.Statx {
	return linux.Statx{Mask: linux.STATX_UID, UID: uid}
}

func gidStat(gid uint32) linux.Statx {
	return linux.Statx{Mask: linux.STATX_GID, GID: gid}
}

func TestHostMetaChownOwnerRefused(t *testing.T) {
	e, ch := newHostMetaCountEnv(t, nil)
	e.writeFile("f", []byte("x"))
	ch.Reset()
	wantErrno(t, "chown to another uid", e.setStat("f", uidStat(uint32(os.Getuid())+1)), linuxerr.EPERM)
	if got := ch.Got("chownChildAt"); got != 0 {
		t.Errorf("chownChildAt calls = %d, want 0", got)
	}
	if err := e.setStat("f", uidStat(uint32(os.Getuid()))); err != nil {
		t.Fatalf("chown to the owner: %v", err)
	}
	if got := ch.Got("chownChildAt"); got != 1 {
		t.Errorf("chownChildAt calls = %d, want 1", got)
	}
}

// secondGroup returns a group of the process other than its primary group, or
// -1.
func secondGroup(t *testing.T) int {
	t.Helper()
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range groups {
		if g != os.Getgid() {
			return g
		}
	}
	return -1
}

func TestHostMetaChgrpMemberAndNonMember(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may change to any group")
	}
	g2 := secondGroup(t)
	if g2 < 0 {
		t.Skip("the process has no second group")
	}
	const foreign = 65533
	groups, _ := os.Getgroups()
	for _, g := range groups {
		if g == foreign {
			t.Skip("the process is a member of the foreign test group")
		}
	}
	e, ch := newHostMetaCountEnv(t, nil)
	var extra []auth.KGID
	for _, g := range groups {
		extra = append(extra, auth.KGID(g))
	}
	hostID := auth.NewUserCredentials(auth.KUID(os.Getuid()), auth.KGID(os.Getgid()), extra, nil, e.creds.UserNamespace)
	for name, creds := range map[string]*auth.Credentials{"root": e.creds, "host identity": hostID} {
		p := "f-" + strings.ReplaceAll(name, " ", "-")
		e.writeFile(p, []byte("x"))
		if err := e.setStatAs(creds, p, gidStat(uint32(g2))); err != nil {
			t.Fatalf("%s: chgrp to a member group: %v", name, err)
		}
		if got := int(hostStat(t, e.host(p)).Gid); got != g2 {
			t.Errorf("%s: host gid = %d, want %d", name, got, g2)
		}
		before := ch.Got("chownChildAt")
		wantErrno(t, name+": chgrp to a foreign group", e.setStatAs(creds, p, gidStat(foreign)), linuxerr.EPERM)
		if got := int(hostStat(t, e.host(p)).Gid); got != g2 {
			t.Errorf("%s: host gid after refusal = %d, want %d", name, got, g2)
		}
		if name == "host identity" && ch.Got("chownChildAt") != before {
			t.Errorf("%s: the Sentry should refuse before the host call", name)
		}
	}
}

func TestHostMetaChownClearsSetID(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root keeps the set-group-ID bit")
	}
	e := newHostMetaEnv(t, false, func(dir string) {
		if err := os.WriteFile(dir+"/f", []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir+"/f", 0o2755); err != nil {
			t.Skipf("set-group-ID on a file: %v", err)
		}
	})
	if hostPerm(t, e.host("f"))&0o2000 == 0 {
		t.Skip("the host refused the set-group-ID bit")
	}
	if err := e.setStat("f", uidStat(uint32(os.Getuid()))); err != nil {
		t.Fatalf("chown: %v", err)
	}
	if got := hostPerm(t, e.host("f")); got&0o2000 != 0 {
		t.Errorf("host mode = %o, want the set-group-ID bit cleared", got)
	}
	if st := e.mustStat("f"); st.Mode&0o2000 != 0 {
		t.Errorf("guest mode = %o, want the set-group-ID bit cleared", st.Mode&0o7777)
	}
}

// utimeLogHost records the arguments of utimensAt.
type utimeLogHost struct {
	hostBackend
	mu    sync.Mutex
	calls []struct{ at, mt hostTime }
}

func (h *utimeLogHost) utimensAt(dir hostDirHandle, name string, at, mt hostTime) error {
	h.mu.Lock()
	h.calls = append(h.calls, struct{ at, mt hostTime }{at, mt})
	h.mu.Unlock()
	return h.hostBackend.utimensAt(dir, name, at, mt)
}

func TestHostMetaUtimeNowReachesHost(t *testing.T) {
	dir := resolvedTempDir(t)
	lh := &utimeLogHost{}
	ws, err := openWorkspace(dir, false, workspaceOptions{
		coalesce: defaultCoalesceWindow, metadata: MetadataHost, noOrphanGC: true,
		wrapHost: func(b hostBackend) hostBackend { lh.hostBackend = b; return lh },
	})
	if err != nil {
		t.Fatal(err)
	}
	e := mountEnv(t, ws, dir)
	t.Cleanup(func() {
		e.root.DecRef(e.ctx)
		_ = ws.Close()
	})
	e.writeFile("f", []byte("x"))
	if err := e.setStat("f", linux.Statx{Mask: linux.STATX_ATIME | linux.STATX_MTIME,
		Atime: linux.StatxTimestamp{Nsec: linux.UTIME_NOW}, Mtime: linux.StatxTimestamp{Nsec: linux.UTIME_NOW}}); err != nil {
		t.Fatal(err)
	}
	want := time.Unix(1_000_000, 0)
	if err := e.setStat("f", linux.Statx{Mask: linux.STATX_MTIME, Mtime: linux.NsecToStatxTimestamp(want.UnixNano())}); err != nil {
		t.Fatal(err)
	}
	if len(lh.calls) != 2 {
		t.Fatalf("utimensAt calls = %d, want 2", len(lh.calls))
	}
	if c := lh.calls[0]; !c.at.now || !c.mt.now {
		t.Errorf("UTIME_NOW call = %+v, want now for both times", c)
	}
	if c := lh.calls[1]; c.at.set || !c.mt.set || c.mt.now || !c.mt.t.Equal(want) {
		t.Errorf("explicit call = %+v, want only mtime set to %v", c, want)
	}
	if fi, err := os.Lstat(e.host("f")); err != nil || !fi.ModTime().Equal(want) {
		t.Errorf("host mtime = %v (%v), want %v", fi.ModTime(), err, want)
	}
}

func TestHostMetaXattrs(t *testing.T) {
	e := newHostMetaEnv(t, false, nil)
	e.writeFile("f", []byte("x"))
	if err := unix.Setxattr(e.host("f"), "user.probe", []byte("1"), 0); err != nil {
		t.Skipf("the volume has no user xattrs: %v", err)
	}
	if err := e.vfsObj.SetXattrAt(e.ctx, e.creds, e.pop("f"), &vfs.SetXattrOptions{Name: "user.k", Value: "v"}); err != nil {
		t.Fatalf("set user.k: %v", err)
	}
	buf := make([]byte, 16)
	n, err := unix.Getxattr(e.host("f"), "user.k", buf)
	if err != nil || string(buf[:n]) != "v" {
		t.Errorf("host xattr = %q, %v; want v", buf[:n], err)
	}
	got, err := e.vfsObj.GetXattrAt(e.ctx, e.creds, e.pop("f"), &vfs.GetXattrOptions{Name: "user.k", Size: 16})
	if err != nil || got != "v" {
		t.Errorf("guest xattr = %q, %v; want v", got, err)
	}
	wantErrno(t, "set trusted.k", e.vfsObj.SetXattrAt(e.ctx, e.creds, e.pop("f"), &vfs.SetXattrOptions{Name: "trusted.k", Value: "v"}), linuxerr.EOPNOTSUPP)
	if err := e.vfsObj.MknodAt(e.ctx, e.creds, e.pop("p"), &vfs.MknodOptions{Mode: linux.S_IFIFO | 0o644}); err != nil {
		t.Fatal(err)
	}
	// Linux refuses user.* xattrs on special files with EPERM.
	wantErrno(t, "set user.k on a FIFO", e.vfsObj.SetXattrAt(e.ctx, e.creds, e.pop("p"), &vfs.SetXattrOptions{Name: "user.k", Value: "v"}), linuxerr.EPERM)
	for _, k := range e.ws.meta.keys() {
		if r := e.ws.meta.get(k); r != nil && len(r.attr.Xattrs) != 0 {
			t.Errorf("metadata table holds xattrs for %v", k)
		}
	}
}

func TestHostMetaSymlinkCreatesHostLink(t *testing.T) {
	for _, symlinks := range []SymlinkMode{"", SymlinkHost} {
		t.Run("symlinks="+string(symlinks), func(t *testing.T) {
			dir := resolvedTempDir(t)
			ws, err := openWorkspace(dir, false, workspaceOptions{
				coalesce: defaultCoalesceWindow, metadata: MetadataHost, symlinkMode: symlinks, noOrphanGC: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			e := mountEnv(t, ws, dir)
			t.Cleanup(func() {
				e.root.DecRef(e.ctx)
				_ = ws.Close()
			})
			if err := e.vfsObj.SymlinkAt(e.ctx, e.creds, e.pop("l"), "rel/target"); err != nil {
				t.Fatalf("symlink l: %v", err)
			}
			if err := e.vfsObj.SymlinkAt(e.ctx, e.creds, e.pop("a"), "/abs/target"); err != nil {
				t.Fatalf("symlink a: %v", err)
			}
			for link, want := range map[string]string{"l": "rel/target", "a": "/abs/target"} {
				if got, err := os.Readlink(e.host(link)); err != nil || got != want {
					t.Errorf("host readlink %s = %q, %v; want %q", link, got, err, want)
				}
			}
			if v, err := ws.VirtualSymlinks(); err != nil || len(v) != 0 {
				t.Errorf("VirtualSymlinks() = %v, %v; want none", v, err)
			}
			st, err := e.lstat("l")
			if err != nil {
				t.Fatalf("lstat l: %v", err)
			}
			if st.UID != uint32(os.Getuid()) || st.Mode&linux.S_IFMT != linux.S_IFLNK {
				t.Errorf("lstat l = uid %d mode %o", st.UID, st.Mode)
			}
			_, err = e.lstat("a")
			if symlinks == SymlinkHost {
				if err != nil {
					t.Errorf("lstat a with symlinks=host: %v", err)
				}
			} else {
				wantErrno(t, "lstat of an absolute link without symlinks=host", err, linuxerr.EACCES)
			}
		})
	}
}

func TestHostMetaRenameKeepsLinksNative(t *testing.T) {
	setup := func(dir string) {
		for _, d := range []string{"d", "x", "e"} {
			if err := os.Mkdir(dir+"/"+d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink("../../x", dir+"/d/up"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/x", dir+"/d/abs"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../y", dir+"/x/up2"); err != nil {
			t.Fatal(err)
		}
	}
	e := newHostMetaEnv(t, false, setup)
	if err := e.rename("d", "e/d"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	for link, want := range map[string]string{"e/d/up": "../../x", "e/d/abs": "/x"} {
		if got, err := os.Readlink(e.host(link)); err != nil || got != want {
			t.Errorf("host readlink %s = %q, %v; want %q", link, got, err, want)
		}
	}
	if err := e.vfsObj.RenameAt(e.ctx, e.creds, e.pop("e/d"), e.pop("x"), &vfs.RenameOptions{Flags: linux.RENAME_EXCHANGE}); err != nil {
		t.Fatalf("exchange: %v", err)
	}
	for link, want := range map[string]string{"x/up": "../../x", "x/abs": "/x", "e/d/up2": "../../y"} {
		if got, err := os.Readlink(e.host(link)); err != nil || got != want {
			t.Errorf("host readlink %s = %q, %v; want %q", link, got, err, want)
		}
	}
	if v, err := e.ws.VirtualSymlinks(); err != nil || len(v) != 0 {
		t.Errorf("VirtualSymlinks() = %v, %v; want none", v, err)
	}
	assertNoMetaFilesInDir(t, e.dir)
}

func TestHostMetaHardLinkSharesMode(t *testing.T) {
	e := newHostMetaEnv(t, false, nil)
	e.writeFile("f", []byte("x"))
	if err := e.link("f", "g"); err != nil {
		t.Fatalf("link: %v", err)
	}
	if err := e.setStat("g", modeStat(0o600)); err != nil {
		t.Fatal(err)
	}
	if got := hostPerm(t, e.host("f")); got != 0o600 {
		t.Errorf("host mode of f = %o, want 600", got)
	}
	if st := e.mustStat("f"); st.Mode&0o7777 != 0o600 {
		t.Errorf("guest mode of f = %o, want 600", st.Mode&0o7777)
	}
	if n := e.ws.meta.size(); n != 0 {
		t.Errorf("metadata table holds %d records, want 0", n)
	}
}

// saveRestoreHostMeta saves a host metadata workspace that holds a FIFO and
// restores it into a workspace opened with restoreMeta. It returns the
// restored environment and the error of CompleteRestore.
func saveRestoreHostMeta(t *testing.T, restoreMeta MetadataMode) (*checkpointBundle, vfs.VirtualDentry, gvcontext.Context, error) {
	t.Helper()
	dir := resolvedTempDir(t)
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ws, err := OpenWorkspaceWithOptions(dir, OpenOptions{Metadata: MetadataHost})
	if err != nil {
		t.Fatal(err)
	}
	baseCtx := gvcontext.Background()
	creds := auth.NewRootCredentials(auth.NewRootUserNamespace())
	vfsObj := &vfs.VirtualFilesystem{}
	if err := vfsObj.Init(baseCtx); err != nil {
		t.Fatal(err)
	}
	vfsObj.MustRegisterFilesystemType(Name, FilesystemType{}, &vfs.RegisterFilesystemTypeOptions{AllowUserMount: true})
	mountID := checkpoint.ResourceID{ContainerName: "sandbox-hostmeta", Path: "/w"}
	mntns, err := vfsObj.NewMountNamespace(baseCtx, creds, "", Name, &vfs.MountOptions{
		GetFilesystemOptions: vfs.GetFilesystemOptions{
			InternalData: InternalFilesystemOptions{Workspace: ws, UniqueID: mountID},
		},
	}, testNSFS{})
	if err != nil {
		t.Fatal(err)
	}
	root := mntns.Root(baseCtx)
	ctx := cookieContext{vfs.WithMountNamespace(baseCtx, mntns)}
	pop := func(p string) *vfs.PathOperation {
		return &vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse(p)}
	}
	if err := vfsObj.MknodAt(ctx, creds, pop("p"), &vfs.MknodOptions{Mode: linux.S_IFIFO | 0o660}); err != nil {
		t.Fatal(err)
	}
	if _, err := vfsObj.StatAt(ctx, creds, pop("p"), &vfs.StatOptions{Mask: linux.STATX_BASIC_STATS}); err != nil {
		t.Fatal(err)
	}
	if err := vfsObj.PrepareSave(ctx, vfs.PrepareSaveOptions{}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := state.Save(goContext.Background(), &buf, &checkpointBundle{vfsObj: vfsObj, mntns: mntns, root: root}); err != nil {
		t.Fatal(err)
	}
	root.DecRef(ctx)
	mntns.DecRef(baseCtx)
	vfsObj.Release(baseCtx)
	if err := ws.Close(); err != nil {
		t.Fatal(err)
	}

	restoredWS, err := OpenWorkspaceWithOptions(dir, OpenOptions{Metadata: restoreMeta, RestoreMode: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restoredWS.Close() })
	var restored checkpointBundle
	if _, err := state.Load(WithRestoreWorkspace(goContext.Background(), mountID, restoredWS), bytes.NewReader(buf.Bytes()), &restored); err != nil {
		t.Fatal(err)
	}
	restoreBase := WithRestoreWorkspaceContext(gvcontext.Background(), mountID, restoredWS)
	restoreCtx := cookieContext{vfs.WithMountNamespace(restoreBase, restored.mntns)}
	err = restored.vfsObj.CompleteRestore(restoreCtx, &vfs.CompleteRestoreOptions{})
	t.Cleanup(func() {
		restored.root.DecRef(restoreCtx)
		restored.mntns.DecRef(restoreBase)
		restored.vfsObj.Release(restoreBase)
	})
	return &restored, restored.root, restoreCtx, err
}

func TestHostMetaSaveRestoreSpecial(t *testing.T) {
	restored, root, ctx, err := saveRestoreHostMeta(t, MetadataHost)
	if err != nil {
		t.Fatalf("CompleteRestore: %v", err)
	}
	creds := auth.NewRootCredentials(auth.NewRootUserNamespace())
	st, err := restored.vfsObj.StatAt(ctx, creds, &vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse("p")}, &vfs.StatOptions{Mask: linux.STATX_BASIC_STATS})
	if err != nil {
		t.Fatalf("stat after restore: %v", err)
	}
	if st.Mode&linux.S_IFMT != linux.S_IFIFO || st.Mode&0o7777 != 0o660 {
		t.Errorf("mode after restore = %o, want a FIFO with 660", st.Mode)
	}
}

func TestHostMetaSaveRestoreModeMismatch(t *testing.T) {
	_, _, _, err := saveRestoreHostMeta(t, MetadataVirtual)
	if err == nil || !strings.Contains(err.Error(), "metadata mode mismatch") {
		t.Fatalf("CompleteRestore = %v, want a metadata mode mismatch error", err)
	}
	var corrupt vfs.ErrCorruption
	if !errors.As(err, &corrupt) {
		t.Errorf("error %T is not vfs.ErrCorruption", err)
	}
}
