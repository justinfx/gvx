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

//go:build !linux

package hostfs

import "os"

// The host metadata mode needs Linux. These calls are never reached on another
// host, because the workspace refuses the mode there.

func (h *hostRoot) fchmodFile(*os.File, uint32) error { return errHostUnsupported }

func (h *hostRoot) chmodChildAt(hostDirHandle, string, bool, uint32) error {
	return errHostUnsupported
}

func (h *hostRoot) chownChildAt(hostDirHandle, string, int, int) error { return errHostUnsupported }

func (h *hostRoot) chownDirFD(hostDirHandle, int, int) error { return errHostUnsupported }

func (h *hostRoot) fchownFile(*os.File, int, int) error { return errHostUnsupported }

func (h *hostRoot) utimensAt(hostDirHandle, string, hostTime, hostTime) error {
	return errHostUnsupported
}

func (h *hostRoot) chmodDirFD(hostDirHandle, uint32) error { return errHostUnsupported }

func (h *hostRoot) mkdirPermAt(hostDirHandle, string, uint32) error { return errHostUnsupported }

func (h *hostRoot) hasDefaultACL(hostDirHandle) bool { return false }
