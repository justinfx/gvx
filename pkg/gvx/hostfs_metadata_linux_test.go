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

package gvx

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"z.gfire.dev/gvx/internal/xsys/unix"
	"z.gfire.dev/gvx/pkg/seccomp"
	"z.gfire.dev/gvx/pkg/sentry/platform"
	"z.gfire.dev/gvx/runsc/boot/filter/config"
)

const (
	metadataLockdownChildEnv = "GVX_TEST_METADATA_LOCKDOWN_CHILD"
	metadataLockdownWSEnv    = "GVX_TEST_METADATA_LOCKDOWN_WS"
)

func TestOpenMountsPassesMetadataToHostfs(t *testing.T) {
	hostDir, plainDir := t.TempDir(), t.TempDir()
	cfg := Config{Mounts: []Mount{
		{Kind: MountBind, HostPath: hostDir, GuestPath: "/h", Metadata: MetadataHost},
		{Kind: MountBind, HostPath: plainDir, GuestPath: "/p"},
	}}
	if err := cfg.normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	sb := &Sandbox{cfg: cfg}
	t.Cleanup(func() { _ = sb.closeMounts() })
	if err := sb.openMounts(); err != nil {
		t.Fatalf("openMounts: %v", err)
	}
	got := map[string]bool{}
	for _, m := range sb.mounts {
		if m.workspace != nil {
			got[m.GuestPath] = m.workspace.HostMetadata()
		}
	}
	if len(got) != 2 || !got["/h"] || got["/p"] {
		t.Errorf("HostMetadata by mount = %v, want /h true and /p false", got)
	}
}

func TestMetadataHostWorksUnderHostLockdown(t *testing.T) {
	if os.Getenv(metadataLockdownChildEnv) == "1" {
		wsDir := os.Getenv(metadataLockdownWSEnv)
		cfg := Config{
			NetworkMode:          NetModeNone,
			WorkspacePath:        wsDir,
			WorkspaceMetadata:    MetadataHost,
			WorkspaceSymlinkMode: SymlinkHost,
		}
		if err := cfg.normalize(); err != nil {
			t.Fatalf("normalize: %v", err)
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
		// getgid is not allowed after lockdown; read the ids first.
		uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
		st, err := applyHostfsTestLockdownOpts(sb.lockdownOptions())
		if err != nil {
			t.Fatalf("applyHostfsTestLockdownOpts: %v", err)
		}
		installHostLockdownBridges()
		if !st.Applied || !st.SubprocessBlocked {
			t.Fatalf("lockdown status = %+v, want Applied && SubprocessBlocked", st)
		}

		ws := sb.workspace
		if err := ws.WriteFile("README", []byte("hi"), 0o664); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if err := ws.MkdirAll("sub/bin", 0o775); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := ws.Chmod("README", 0o600); err != nil {
			t.Fatalf("Chmod: %v", err)
		}
		if err := ws.Chown("README", uid, gid); err != nil {
			t.Fatalf("Chown: %v", err)
		}
		if err := ws.Symlink("/etc/hostname", "abs"); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		if err := ws.Rename("sub", "sub2"); err != nil {
			t.Fatalf("Rename: %v", err)
		}
		mt := time.Unix(1_000_000, 0)
		if err := ws.Chtimes("README", &mt, &mt); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}
		if err := ws.Sync(); err != nil {
			t.Fatalf("Sync: %v", err)
		}
		return
	}

	wsDir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.v", "-test.run=^TestMetadataHostWorksUnderHostLockdown$")
	cmd.Env = append(os.Environ(),
		metadataLockdownChildEnv+"=1",
		metadataLockdownWSEnv+"="+wsDir,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("locked child failed: %v\n%s", err, out)
	}
	perm := func(p string) uint32 {
		t.Helper()
		fi, err := os.Lstat(filepath.Join(wsDir, p))
		if err != nil {
			t.Fatal(err)
		}
		return uint32(fi.Sys().(*syscall.Stat_t).Mode) & 0o7777
	}
	if got := perm("README"); got != 0o600 {
		t.Errorf("README mode = %o, want 600", got)
	}
	if got := perm("sub2"); got != 0o775 {
		t.Errorf("sub2 mode = %o, want 775", got)
	}
	if got, err := os.Readlink(filepath.Join(wsDir, "abs")); err != nil || got != "/etc/hostname" {
		t.Errorf("abs = %q, %v; want /etc/hostname", got, err)
	}
	if fi, err := os.Lstat(filepath.Join(wsDir, "README")); err != nil || !fi.ModTime().Equal(time.Unix(1_000_000, 0)) {
		t.Errorf("README mtime = %v, %v", fi.ModTime(), err)
	}
	for _, name := range []string{".gvx_meta", ".gvx_meta.lock"} {
		if _, err := os.Lstat(filepath.Join(wsDir, name)); err == nil {
			t.Errorf("%s exists in a host metadata workspace", name)
		}
	}
}

func TestEmbedderRulesKeepHostMetadataCalls(t *testing.T) {
	plat := platform.StaticSeccompInfo{PlatformName: "test", Filters: seccomp.NewSyscallRules()}
	rules, _ := config.Rules(config.Options{Platform: plat, HostFS: config.HostFSReadWrite})
	for name, sysno := range map[string]uintptr{
		"fchmod":    unix.SYS_FCHMOD,
		"fchownat":  unix.SYS_FCHOWNAT,
		"mkdirat":   unix.SYS_MKDIRAT,
		"symlinkat": unix.SYS_SYMLINKAT,
		"fgetxattr": unix.SYS_FGETXATTR,
	} {
		if !rules.Has(sysno) {
			t.Errorf("the host filesystem rules lack %s, which host metadata mode needs", name)
		}
	}
	rules.Merge(embedderRules(Config{}, true, false))
	for name, sysno := range map[string]uintptr{
		"utimensat": unix.SYS_UTIMENSAT,
		"openat2":   unix.SYS_OPENAT2,
	} {
		if !rules.Has(sysno) {
			t.Errorf("the merged rules lack %s, which host metadata mode needs", name)
		}
	}
	// hostfs changes modes through fchmod on a descriptor. An fchmodat2 rule
	// would let a compromised Sentry chmod any file of the user, because
	// seccomp cannot check a path.
	if rules.Has(unix.SYS_FCHMODAT2) {
		t.Error("the rules allow fchmodat2, which host metadata mode must not need")
	}
}
