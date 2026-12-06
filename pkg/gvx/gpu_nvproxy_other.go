//go:build !linux || !nvproxy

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
	"fmt"

	gvcontext "z.gfire.dev/gvx/pkg/context"
	"z.gfire.dev/gvx/pkg/hostlockdown"
	"z.gfire.dev/gvx/pkg/sentry/kernel"
	"z.gfire.dev/gvx/pkg/sentry/kernel/auth"
	"z.gfire.dev/gvx/pkg/sentry/vfs"
)

// gpuSupported reports whether this build can pass NVIDIA GPUs to the guest.
const gpuSupported = false

// gpuState is empty in builds without GPU support.
type gpuState struct{}

func (s *Sandbox) openGPU() error {
	if s.cfg.GPUs {
		return fmt.Errorf("%w: GPUs need a Linux build with -tags nvproxy", ErrInvalidConfig)
	}
	return nil
}

func (s *Sandbox) closeGPU() {}

func (s *Sandbox) gpuHostMounts() []hostlockdown.HostMount { return nil }

func (s *Sandbox) registerGPU(*kernel.Kernel) error { return nil }

func (s *Sandbox) createGPUDeviceFiles(gvcontext.Context, *vfs.VirtualFilesystem, *auth.Credentials, vfs.VirtualDentry) error {
	return nil
}
