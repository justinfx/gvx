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
)

func TestParseMountMetadataOption(t *testing.T) {
	m, err := ParseMount("type=bind,src=/projects/a,dst=/a,metadata=virtual")
	if err != nil {
		t.Fatalf("ParseMount(metadata=virtual): %v", err)
	}
	if m.Metadata != MetadataVirtual {
		t.Errorf("Metadata = %q, want %q", m.Metadata, MetadataVirtual)
	}

	for _, spec := range []string{
		"type=bind,src=/projects/a,dst=/a,metadata=host",
		"type=bind,src=/projects/a,dst=/a,metadata=HOST",
		"type=bind,src=/projects/a,dst=/a,readonly,metadata=host",
		"type=bind,src=/projects/a,dst=/a,metadata=host,symlinks=host",
	} {
		got, err := ParseMount(spec)
		if runtime.GOOS != "linux" {
			if err == nil {
				t.Errorf("ParseMount(%q) succeeded off Linux, want error", spec)
			} else if !strings.Contains(err.Error(), "Linux") {
				t.Errorf("ParseMount(%q) error %q does not mention Linux", spec, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseMount(%q): %v", spec, err)
		} else if got.Metadata != MetadataHost {
			t.Errorf("ParseMount(%q).Metadata = %q, want %q", spec, got.Metadata, MetadataHost)
		}
	}

	for _, spec := range []string{
		"type=bind,src=/projects/a,dst=/a,metadata",
		"type=bind,src=/projects/a,dst=/a,metadata=",
		"type=bind,src=/projects/a,dst=/a,metadata=virtual,metadata=host",
		"type=bind,src=/projects/a,dst=/a,metadata=bogus",
		"type=volume,src=v,dst=/v,metadata=host",
		"type=volume,src=v,dst=/v,driver=hostfs,metadata=virtual",
		"type=tmpfs,dst=/t,metadata=host",
		"type=overlay,src=base,dst=/ov,metadata=host",
		"type=bind,src=/projects/a,dst=/a,metadata=host,symlinks=contained",
		"type=bind,src=/projects/a,dst=/a,metadata=host,symlinks=virtual",
	} {
		if m, err := ParseMount(spec); err == nil {
			t.Errorf("ParseMount(%q) = %+v, want an error", spec, m)
		}
	}
}

func TestMetadataModeConfigValidation(t *testing.T) {
	t.Setenv(VolumeDirEnv, t.TempDir())
	wsDir := t.TempDir()
	metaDir := t.TempDir()
	filePath := filepath.Join(t.TempDir(), "single.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	invalid := []struct {
		name string
		cfg  Config
	}{
		{"WorkspaceMetadata without WorkspacePath", Config{WorkspaceMetadata: MetadataVirtual}},
		{"invalid WorkspaceMetadata", Config{WorkspacePath: wsDir, WorkspaceMetadata: "bogus"}},
		{"invalid Mount.Metadata", Config{Mounts: []Mount{{Kind: MountBind, HostPath: wsDir, GuestPath: "/w", Metadata: "bogus"}}}},
		{"Metadata on tmpfs", Config{Mounts: []Mount{{Kind: MountTmpfs, GuestPath: "/t", Metadata: MetadataVirtual}}}},
		{"Metadata on volume", Config{Mounts: []Mount{{Kind: MountVolume, VolumeName: "vol", Driver: DriverHostfs, GuestPath: "/v", Metadata: MetadataVirtual}}}},
		{"HostIdentity with User", Config{HostIdentity: true, User: "1000"}},
		{"Metadata on single-file bind mount", Config{Mounts: []Mount{{Kind: MountBind, HostPath: filePath, GuestPath: "/f", Metadata: MetadataVirtual}}}},
	}
	hostCfgs := []struct {
		name string
		cfg  Config
	}{
		{"host with WorkspaceMetaDir", Config{WorkspacePath: wsDir, WorkspaceMetaDir: metaDir, WorkspaceMetadata: MetadataHost}},
		{"host with WorkspaceSymlinkMode contained", Config{WorkspacePath: wsDir, WorkspaceSymlinkMode: SymlinkContained, WorkspaceMetadata: MetadataHost}},
		{"host with WorkspaceSymlinkMode virtual", Config{WorkspacePath: wsDir, WorkspaceSymlinkMode: SymlinkVirtual, WorkspaceMetadata: MetadataHost}},
		{"host mount with MetaDir", Config{Mounts: []Mount{{Kind: MountBind, HostPath: wsDir, GuestPath: "/w", MetaDir: metaDir, Metadata: MetadataHost}}}},
		{"host mount with SymlinkMode contained", Config{Mounts: []Mount{{Kind: MountBind, HostPath: wsDir, GuestPath: "/w", SymlinkMode: SymlinkContained, Metadata: MetadataHost}}}},
	}
	invalid = append(invalid, hostCfgs...)
	if runtime.GOOS != "linux" {
		invalid = append(invalid,
			struct {
				name string
				cfg  Config
			}{"host workspace off Linux", Config{WorkspacePath: wsDir, WorkspaceMetadata: MetadataHost}},
			struct {
				name string
				cfg  Config
			}{"host mount off Linux", Config{Mounts: []Mount{{Kind: MountBind, HostPath: wsDir, GuestPath: "/w", Metadata: MetadataHost}}}},
		)
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			if err := cfg.normalize(); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("normalize() = %v, want ErrInvalidConfig", err)
			}
		})
	}

	valid := []Config{
		{WorkspacePath: wsDir, WorkspaceMetadata: MetadataVirtual},
		{Mounts: []Mount{{Kind: MountBind, HostPath: wsDir, GuestPath: "/w", Metadata: MetadataVirtual}}},
	}
	if runtime.GOOS == "linux" {
		valid = append(valid,
			Config{WorkspacePath: wsDir, WorkspaceMetadata: MetadataHost},
			Config{WorkspacePath: wsDir, WorkspaceMetadata: MetadataHost, WorkspaceSymlinkMode: SymlinkHost},
			Config{Mounts: []Mount{{Kind: MountBind, HostPath: wsDir, GuestPath: "/w", Metadata: MetadataHost}}},
		)
	}
	for i, cfg := range valid {
		if err := cfg.normalize(); err != nil {
			t.Errorf("valid config %d: normalize() = %v", i, err)
		}
	}
}

func TestOpenMountsMetadataConflictValidation(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("metadata=host is Linux only")
	}
	root := t.TempDir()
	inner := filepath.Join(root, "inner")
	if err := os.Mkdir(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()

	open := func(t *testing.T, mounts ...Mount) error {
		t.Helper()
		cfg := Config{Mounts: mounts}
		if err := cfg.normalize(); err != nil {
			t.Fatalf("normalize: %v", err)
		}
		sb := &Sandbox{cfg: cfg}
		t.Cleanup(func() { _ = sb.closeMounts() })
		return sb.openMounts()
	}
	t.Run("same path, different modes", func(t *testing.T) {
		err := open(t,
			Mount{Kind: MountBind, HostPath: root, GuestPath: "/a", Metadata: MetadataHost},
			Mount{Kind: MountBind, HostPath: root, GuestPath: "/b", ReadOnly: true},
		)
		if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "Metadata") {
			t.Fatalf("openMounts = %v, want an ErrInvalidConfig about Metadata", err)
		}
	})
	t.Run("nested paths, different modes", func(t *testing.T) {
		err := open(t,
			Mount{Kind: MountBind, HostPath: root, GuestPath: "/a", Metadata: MetadataHost},
			Mount{Kind: MountBind, HostPath: inner, GuestPath: "/a/b"},
		)
		if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "nest") {
			t.Fatalf("openMounts = %v, want an ErrInvalidConfig about nesting", err)
		}
	})
	t.Run("same mode on one path", func(t *testing.T) {
		cfg := Config{Mounts: []Mount{
			{Kind: MountBind, HostPath: root, GuestPath: "/ro", ReadOnly: true, Metadata: MetadataHost},
			{Kind: MountBind, HostPath: root, GuestPath: "/rw", Metadata: MetadataHost},
		}}
		if err := cfg.normalize(); err != nil {
			t.Fatal(err)
		}
		sb := &Sandbox{cfg: cfg}
		t.Cleanup(func() { _ = sb.closeMounts() })
		if err := sb.openMounts(); err != nil {
			t.Fatalf("openMounts: %v", err)
		}
		for _, ws := range sb.workspaces {
			if !ws.HostMetadata() {
				t.Error("workspace is not in host metadata mode")
			}
		}
	})
	t.Run("different modes on separate trees", func(t *testing.T) {
		err := open(t,
			Mount{Kind: MountBind, HostPath: root, GuestPath: "/a", Metadata: MetadataHost},
			Mount{Kind: MountBind, HostPath: other, GuestPath: "/b"},
		)
		if err != nil {
			t.Fatalf("openMounts: %v", err)
		}
	})
}
