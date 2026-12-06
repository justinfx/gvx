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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"z.gfire.dev/gvx/pkg/abi/linux"
	"z.gfire.dev/gvx/pkg/errors/linuxerr"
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
