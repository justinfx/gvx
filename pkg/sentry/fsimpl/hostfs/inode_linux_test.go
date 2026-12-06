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
	"syscall"
	"testing"

	"z.gfire.dev/gvx/internal/xsys/unix"
)

func TestStatxToHostInfoOwner(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	info, err := statxInfo(unix.AT_FDCWD, p, unix.AT_SYMLINK_NOFOLLOW)
	if err != nil {
		t.Fatal(err)
	}
	if info.uid != uint32(os.Getuid()) || info.uid != st.Uid {
		t.Errorf("uid = %d, want %d", info.uid, st.Uid)
	}
	if info.gid != st.Gid {
		t.Errorf("gid = %d, want %d", info.gid, st.Gid)
	}
}
