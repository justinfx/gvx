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

import "os"

// hostOps holds the host calls of the extended operations of GVXIP-001
// section 4.3. Each platform file set implements them on hostRoot. A call that
// the host cannot perform returns errHostUnsupported, and the caller then takes
// the translation path that the volume capabilities name.
type hostOps interface {
	// exchange swaps the entries oldRel and newRel in one atomic host call.
	// Both entries must exist. Only a host with WorkspaceCaps.NativeRenameSwap
	// implements it.
	exchange(oldRel, newRel string) error

	// statfs reports the capacity of the volume that holds the workspace.
	statfs() (hostVolume, error)

	// openAnonAt creates an unnamed regular file in the directory dir and
	// returns it open for reading and writing. The host removes the file when
	// the last descriptor closes. Only Linux implements it.
	openAnonAt(dir hostDirHandle) (*os.File, error)

	// fchmodFile sets the mode of an open file. Only Linux implements it, for
	// the host metadata mode.
	fchmodFile(f *os.File, mode uint32) error

	// chmodChildAt sets the mode of the regular file or directory name in
	// dir. It opens the entry beneath dir without following a link and calls
	// fchmod(2) on the descriptor. A file that the owner can neither read nor
	// write fails with EACCES. Only Linux implements it.
	chmodChildAt(dir hostDirHandle, name string, isDir bool, mode uint32) error

	// chownChildAt sets the group, and the owner when uid is not -1, of the
	// entry name in dir, including a symbolic link. -1 keeps a value. Only
	// Linux implements it.
	chownChildAt(dir hostDirHandle, name string, uid, gid int) error

	// chownDirFD is chownChildAt for the directory that dir names.
	chownDirFD(dir hostDirHandle, uid, gid int) error

	// fchownFile is chownChildAt for an open file.
	fchownFile(f *os.File, uid, gid int) error

	// utimensAt sets the times of name in dir like chtimesAt, and keeps
	// UTIME_NOW, which needs write permission instead of ownership. The name
	// "." sets the times of dir itself. Only Linux implements it.
	utimensAt(dir hostDirHandle, name string, at, mt hostTime) error

	// chmodDirFD sets the mode of the directory that dir names. Only Linux
	// implements it.
	chmodDirFD(dir hostDirHandle, mode uint32) error

	// mkdirPermAt is mkdirAt with an explicit mode. Only Linux implements it.
	mkdirPermAt(dir hostDirHandle, name string, perm uint32) error

	// hasDefaultACL reports whether the directory carries a default POSIX
	// ACL. The host kernel then ignores the umask of the process on create.
	// An error of any kind answers false.
	hasDefaultACL(dir hostDirHandle) bool
}
