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
	"fmt"
	"os"

	"z.gfire.dev/gvx/internal/xsys/unix"
)

// defaultACLAttr is the extended attribute that holds the default POSIX ACL of
// a directory.
const defaultACLAttr = "system.posix_acl_default"

// fchmodFile implements hostOps.fchmodFile.
func (h *hostRoot) fchmodFile(f *os.File, mode uint32) error {
	err := withFileFD(f, func(fd int) error {
		return retryEINTR(func() error { return unix.Fchmod(fd, mode) })
	})
	if err != nil {
		return fmt.Errorf("hostfs: fchmod: %w", err)
	}
	return nil
}

// chmodDirFD implements hostOps.chmodDirFD.
func (h *hostRoot) chmodDirFD(dir hostDirHandle, mode uint32) error {
	if err := retryEINTR(func() error { return unix.Fchmod(int(dir), mode) }); err != nil {
		return fmt.Errorf("hostfs: fchmod directory: %w", err)
	}
	return nil
}

// mkdirPermAt implements hostOps.mkdirPermAt.
func (h *hostRoot) mkdirPermAt(dir hostDirHandle, name string, perm uint32) error {
	if err := checkChildName(name); err != nil {
		return err
	}
	return mkdirIn(int(dir), name, name, perm)
}

// hasDefaultACL implements hostOps.hasDefaultACL. It is true only when the
// attribute exists and is not empty.
func (h *hostRoot) hasDefaultACL(dir hostDirHandle) bool {
	var n int
	err := retryEINTR(func() error {
		var gerr error
		n, gerr = unix.Fgetxattr(int(dir), defaultACLAttr, nil)
		return gerr
	})
	return err == nil && n > 0
}
