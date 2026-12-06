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
	"errors"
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

// chmodChildAt implements hostOps.chmodChildAt. The mode goes through fchmod on
// a descriptor, so no host call names a path: seccomp cannot inspect a path,
// and Landlock does not cover chmod.
func (h *hostRoot) chmodChildAt(dir hostDirHandle, name string, isDir bool, mode uint32) error {
	if err := checkChildName(name); err != nil {
		return err
	}
	if isDir {
		fd, err := openatRetry(int(dir), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			if errors.Is(err, unix.ELOOP) {
				return ErrPathTraversal
			}
			return fmt.Errorf("hostfs: open directory %q: %w", name, err)
		}
		defer func() { _ = unix.Close(fd) }()
		if err := retryEINTR(func() error { return unix.Fchmod(fd, mode) }); err != nil {
			return fmt.Errorf("hostfs: fchmod %q: %w", name, err)
		}
		return nil
	}
	f, err := openIn(int(dir), name, name, os.O_RDONLY, 0)
	if errors.Is(err, unix.EACCES) {
		f, err = openIn(int(dir), name, name, os.O_WRONLY, 0)
	}
	if err != nil {
		return err
	}
	return errors.Join(h.fchmodFile(f, mode), f.Close())
}

// chownChildAt implements hostOps.chownChildAt. The O_PATH descriptor of a
// symbolic link names the link itself, so fchownat with AT_EMPTY_PATH and
// AT_SYMLINK_NOFOLLOW changes the link and never its target.
func (h *hostRoot) chownChildAt(dir hostDirHandle, name string, uid, gid int) error {
	if err := checkChildName(name); err != nil {
		return err
	}
	fd, err := openatRetry(int(dir), name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("hostfs: open %q: %w", name, err)
	}
	defer func() { _ = unix.Close(fd) }()
	return fchownFD(fd, uid, gid)
}

// chownDirFD implements hostOps.chownDirFD.
func (h *hostRoot) chownDirFD(dir hostDirHandle, uid, gid int) error {
	return fchownFD(int(dir), uid, gid)
}

// fchownFile implements hostOps.fchownFile.
func (h *hostRoot) fchownFile(f *os.File, uid, gid int) error {
	return withFileFD(f, func(fd int) error { return fchownFD(fd, uid, gid) })
}

// fchownFD changes the owner and group of the object that fd names. The flags
// are the only ones that the seccomp rule of the host file system allows.
func fchownFD(fd, uid, gid int) error {
	err := retryEINTR(func() error {
		return unix.Fchownat(fd, "", uid, gid, unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW)
	})
	if err != nil {
		return fmt.Errorf("hostfs: fchownat: %w", err)
	}
	return nil
}

// utimensAt implements hostOps.utimensAt.
func (h *hostRoot) utimensAt(dir hostDirHandle, name string, at, mt hostTime) error {
	if name != "." {
		if err := checkChildName(name); err != nil {
			return err
		}
	}
	ts := []unix.Timespec{at.timespec(), mt.timespec()}
	err := retryEINTR(func() error {
		return unix.UtimesNanoAt(int(dir), name, ts, unix.AT_SYMLINK_NOFOLLOW)
	})
	if err != nil {
		return fmt.Errorf("hostfs: set times of %q: %w", name, err)
	}
	return nil
}

// timespec converts t to the argument of utimensat.
func (t hostTime) timespec() unix.Timespec {
	switch {
	case t.now:
		return unix.Timespec{Nsec: unix.UTIME_NOW}
	case t.set:
		return unix.NsecToTimespec(t.t.UnixNano())
	}
	return unix.Timespec{Nsec: unix.UTIME_OMIT}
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
