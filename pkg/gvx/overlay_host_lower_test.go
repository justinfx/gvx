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

package gvx

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"z.gfire.dev/gvx/pkg/abi/linux"
	gvcontext "z.gfire.dev/gvx/pkg/context"
	"z.gfire.dev/gvx/pkg/sentry/fsimpl/ext4lite"
	"z.gfire.dev/gvx/pkg/sentry/kernel/auth"
	"z.gfire.dev/gvx/pkg/sentry/ktime"
	"z.gfire.dev/gvx/pkg/sentry/vfs"
)

func TestParseMountOverlayHostLower(t *testing.T) {
	got, err := ParseMount("type=overlay,src=/host/tree,dst=/mnt/tree,driver=hostfs,tmpfs-size=8m")
	if err != nil {
		t.Fatalf("ParseMount: %v", err)
	}
	want := Mount{Kind: MountOverlay, HostPath: "/host/tree", GuestPath: "/mnt/tree", Driver: DriverHostfs, TmpfsSizeBytes: 8 << 20}
	if got != want {
		t.Fatalf("ParseMount = %+v, want %+v", got, want)
	}
	if got, err = ParseMount("type=overlay,src=/host/tree,dst=/mnt/tree,driver=hostfs,symlinks=contained"); err != nil || got.SymlinkMode != SymlinkContained {
		t.Fatalf("ParseMount(symlinks) = %+v, %v", got, err)
	}
	if runtime.GOOS == "linux" {
		if got, err = ParseMount("type=overlay,src=/host/tree,dst=/mnt/tree,driver=hostfs,symlinks=host,metadata=host"); err != nil || got.Metadata != MetadataHost || got.SymlinkMode != SymlinkHost {
			t.Fatalf("ParseMount(metadata=host) = %+v, %v", got, err)
		}
	}
	for _, spec := range []string{
		"type=overlay,src=base-vol,dst=/mnt/tree,metadata=host",
		"type=overlay,src=/imgs/base.ext4,dst=/mnt/tree,metadata=host",
		"type=overlay,src=base-vol,dst=/mnt/tree,driver=hostfs",
		"type=overlay,src=/imgs/base.ext4,dst=/mnt/tree,symlinks=contained",
		"type=overlay,src=base-vol,dst=/mnt/tree,symlinks=contained",
	} {
		if m, err := ParseMount(spec); err == nil {
			t.Errorf("ParseMount(%q) = %+v, want an error", spec, m)
		}
	}
	for _, m := range []Mount{
		{Kind: MountOverlay, HostPath: "/h", GuestPath: "/m"},
		{Kind: MountOverlay, Driver: DriverHostfs, GuestPath: "/m"},
		{Kind: MountOverlay, Driver: DriverHostfs, HostPath: "/h", VolumeName: "v", GuestPath: "/m"},
	} {
		if err := m.validate(); err == nil {
			t.Errorf("validate(%+v) = nil, want an error", m)
		}
	}
	if err := (Mount{Kind: MountOverlay, Driver: DriverHostfs, HostPath: "/h", GuestPath: "/m"}).validate(); err != nil {
		t.Errorf("validate(host lower) = %v", err)
	}
}

func TestOverlayHostLowerCheckpointRejected(t *testing.T) {
	cfg := Config{
		CheckpointDir: t.TempDir(),
		Mounts:        []Mount{{Kind: MountOverlay, Driver: DriverHostfs, HostPath: t.TempDir(), GuestPath: "/m"}},
	}
	if err := cfg.normalizeWithMode(true); !errors.Is(err, ErrCheckpointHostOverlay) {
		t.Fatalf("normalize with CheckpointDir = %v, want ErrCheckpointHostOverlay", err)
	}
}

// TestOverlayHostLowerReadsHostAndKeepsWritesInUpper mounts an overlay over a
// host directory and checks that the guest reads the host files, and that
// guest writes, new files and deletes stay in the upper layer.
func TestOverlayHostLowerReadsHostAndKeepsWritesInUpper(t *testing.T) {
	host := t.TempDir()
	if err := os.WriteFile(filepath.Join(host, "keep.txt"), []byte("host-v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host, "gone.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(host, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		OCICacheDir: filepath.Join(t.TempDir(), "cache"),
		Mounts:      []Mount{{Kind: MountOverlay, Driver: DriverHostfs, HostPath: host, GuestPath: "/data"}},
	}
	if err := cfg.normalizeWithMode(true); err != nil {
		t.Fatalf("normalizeWithMode: %v", err)
	}
	sb := &Sandbox{cfg: cfg}
	if err := sb.openMounts(); err != nil {
		t.Fatalf("openMounts: %v", err)
	}
	defer func() {
		if err := sb.closeMounts(); err != nil {
			t.Fatalf("closeMounts: %v", err)
		}
	}()
	if !sb.usesHostDirs() {
		t.Fatal("usesHostDirs = false, want true for an overlay over a host directory")
	}
	if hm := sb.hostMounts(); len(hm) != 1 || !hm[0].ReadOnly {
		t.Fatalf("hostMounts = %+v, want one read-only entry", hm)
	}

	mf := newTestMemoryFile(t, "overlay-host-lower-test")
	sb.memFile = mf
	sb.attachChunkMemory()
	clock := &ktime.SyntheticClock{}
	clock.Store(ktime.FromNanoseconds(1_700_000_000_000_000_000))
	creds := auth.NewRootCredentials(auth.NewRootUserNamespace())
	sctx := newTestSentryContext(t, mf, clock, creds)
	vfsObj := &vfs.VirtualFilesystem{}
	if err := vfsObj.Init(sctx); err != nil {
		t.Fatalf("vfs.Init: %v", err)
	}
	defer vfsObj.Release(sctx)
	if err := registerKernelVFS(vfsObj, nil); err != nil {
		t.Fatalf("registerKernelVFS: %v", err)
	}
	mntns, err := vfsObj.NewMountNamespace(sctx, creds, "", "tmpfs", &vfs.MountOptions{}, nil)
	if err != nil {
		t.Fatalf("NewMountNamespace: %v", err)
	}
	defer mntns.DecRef(sctx)
	sctx = vfs.WithMountNamespace(sctx, mntns)
	root := mntns.Root(sctx)
	defer root.DecRef(sctx)
	mountSubfs := func(target, fsName string, opts *vfs.MountOptions) error {
		pop := vfs.PathOperation{Root: root, Start: root, Path: makeFPath(target)}
		_, mErr := vfsObj.MountAt(sctx, creds, "", &pop, fsName, opts)
		return mErr
	}
	sharedRO := make(map[*ext4lite.Volume]sharedExt4FS)
	if err := sb.mountUserMount(sctx, vfsObj, creds, root, sb.mounts[0], mountSubfs, sharedRO); err != nil {
		t.Fatalf("mountUserMount: %v", err)
	}
	releaseSharedExt4FS(sctx, sharedRO)

	check := func(sctx gvcontext.Context) {
		if got := vfsReadAll(t, sctx, vfsObj, creds, root, "/data/keep.txt"); got != "host-v1\n" {
			t.Fatalf("keep.txt = %q, want the host content", got)
		}
		if err := vfsWriteFile(sctx, vfsObj, creds, root, "/data/keep.txt", []byte("guest-v2\n"), 0o644); err != nil {
			t.Fatalf("write keep.txt: %v", err)
		}
		if err := vfsWriteFile(sctx, vfsObj, creds, root, "/data/sub/new.txt", []byte("new\n"), 0o644); err != nil {
			t.Fatalf("write sub/new.txt: %v", err)
		}
		pop := vfs.PathOperation{Root: root, Start: root, Path: makeFPath("/data/gone.txt")}
		if err := vfsObj.UnlinkAt(sctx, creds, &pop); err != nil {
			t.Fatalf("unlink gone.txt: %v", err)
		}
		if got := vfsReadAll(t, sctx, vfsObj, creds, root, "/data/keep.txt"); got != "guest-v2\n" {
			t.Fatalf("keep.txt after write = %q", got)
		}
		statPop := vfs.PathOperation{Root: root, Start: root, Path: makeFPath("/data/gone.txt")}
		if _, err := vfsObj.StatAt(sctx, creds, &statPop, &vfs.StatOptions{Mask: linux.STATX_MODE}); err == nil {
			t.Fatal("gone.txt still visible in the guest after unlink")
		}
	}
	check(sctx)

	if b, err := os.ReadFile(filepath.Join(host, "keep.txt")); err != nil || string(b) != "host-v1\n" {
		t.Fatalf("host keep.txt = %q, %v; want it unchanged", b, err)
	}
	if _, err := os.Stat(filepath.Join(host, "gone.txt")); err != nil {
		t.Fatalf("host gone.txt: %v; want it kept", err)
	}
	if _, err := os.Stat(filepath.Join(host, "sub", "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("host sub/new.txt: %v; want it absent", err)
	}
	ents, _ := os.ReadDir(host)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".gvx") {
			t.Fatalf("host directory gained %q", e.Name())
		}
	}
}

// TestOverlayHostLowerMetadataHost checks that metadata=host on the lower
// layer shows the host owner of a file that hostfs has no record of.
func TestOverlayHostLowerMetadataHost(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("metadata=host is Linux only")
	}
	host := t.TempDir()
	if err := os.WriteFile(filepath.Join(host, "f"), []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		OCICacheDir: filepath.Join(t.TempDir(), "cache"),
		Mounts:      []Mount{{Kind: MountOverlay, Driver: DriverHostfs, HostPath: host, GuestPath: "/data", Metadata: MetadataHost}},
	}
	if err := cfg.normalizeWithMode(true); err != nil {
		t.Fatalf("normalizeWithMode: %v", err)
	}
	sb := &Sandbox{cfg: cfg}
	if err := sb.openMounts(); err != nil {
		t.Fatalf("openMounts: %v", err)
	}
	defer sb.closeMounts()
	if sb.mounts[0].workspace == nil || !sb.mounts[0].workspace.ReadOnly() {
		t.Fatal("overlay lower workspace missing or writable")
	}
	mf := newTestMemoryFile(t, "overlay-host-lower-meta")
	sb.memFile = mf
	sb.attachChunkMemory()
	clock := &ktime.SyntheticClock{}
	creds := auth.NewRootCredentials(auth.NewRootUserNamespace())
	sctx := newTestSentryContext(t, mf, clock, creds)
	vfsObj := &vfs.VirtualFilesystem{}
	if err := vfsObj.Init(sctx); err != nil {
		t.Fatalf("vfs.Init: %v", err)
	}
	defer vfsObj.Release(sctx)
	if err := registerKernelVFS(vfsObj, nil); err != nil {
		t.Fatalf("registerKernelVFS: %v", err)
	}
	mntns, err := vfsObj.NewMountNamespace(sctx, creds, "", "tmpfs", &vfs.MountOptions{}, nil)
	if err != nil {
		t.Fatalf("NewMountNamespace: %v", err)
	}
	defer mntns.DecRef(sctx)
	sctx = vfs.WithMountNamespace(sctx, mntns)
	root := mntns.Root(sctx)
	defer root.DecRef(sctx)
	mountSubfs := func(target, fsName string, opts *vfs.MountOptions) error {
		pop := vfs.PathOperation{Root: root, Start: root, Path: makeFPath(target)}
		_, mErr := vfsObj.MountAt(sctx, creds, "", &pop, fsName, opts)
		return mErr
	}
	sharedRO := make(map[*ext4lite.Volume]sharedExt4FS)
	if err := sb.mountUserMount(sctx, vfsObj, creds, root, sb.mounts[0], mountSubfs, sharedRO); err != nil {
		t.Fatalf("mountUserMount: %v", err)
	}
	pop := vfs.PathOperation{Root: root, Start: root, Path: makeFPath("/data/f")}
	st, err := vfsObj.StatAt(sctx, creds, &pop, &vfs.StatOptions{Mask: linux.STATX_MODE | linux.STATX_UID | linux.STATX_GID})
	if err != nil {
		t.Fatalf("StatAt: %v", err)
	}
	if int(st.UID) != os.Getuid() || int(st.GID) != os.Getgid() || st.Mode&0o777 != 0o640 {
		t.Fatalf("stat = uid %d gid %d mode %o, want host %d %d 640", st.UID, st.GID, st.Mode&0o777, os.Getuid(), os.Getgid())
	}
}
