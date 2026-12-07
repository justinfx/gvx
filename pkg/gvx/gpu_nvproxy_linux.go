//go:build linux && nvproxy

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
	"os"
	"regexp"
	"sort"
	"strconv"

	"z.gfire.dev/gvx/internal/xsys/unix"

	"z.gfire.dev/gvx/pkg/abi/linux"
	"z.gfire.dev/gvx/pkg/abi/nvgpu"
	gvcontext "z.gfire.dev/gvx/pkg/context"
	"z.gfire.dev/gvx/pkg/hostlockdown"
	"z.gfire.dev/gvx/pkg/seccomp"
	"z.gfire.dev/gvx/pkg/sentry/devices/nvproxy"
	"z.gfire.dev/gvx/pkg/sentry/devices/nvproxy/nvconf"
	"z.gfire.dev/gvx/pkg/sentry/fsimpl/dev"
	"z.gfire.dev/gvx/pkg/sentry/kernel"
	"z.gfire.dev/gvx/pkg/sentry/kernel/auth"
	"z.gfire.dev/gvx/pkg/sentry/vfs"
	"z.gfire.dev/gvx/runsc/boot/filter/config"
)

// gpuSupported reports whether this build can pass NVIDIA GPUs to the guest.
const gpuSupported = true

// defaultGPUCaps are the driver capabilities exposed when Config.GPUCaps is
// empty, as with NVIDIA_DRIVER_CAPABILITIES unset in nvidia-container-toolkit.
const defaultGPUCaps = "compute,utility"

// gpuState holds the host NVIDIA state that the sandbox opens before lockdown.
type gpuState struct {
	devDir  *os.File
	abi     nvconf.DriverVersion
	caps    nvconf.DriverCaps
	host    *nvconf.HostSettings
	minors  []uint32
	devInfo *nvproxy.DeviceInfo
}

var nvidiaMinorName = regexp.MustCompile(`^nvidia([0-9]+)$`)

// openGPU probes the host NVIDIA driver and opens /dev before lockdown.
func (s *Sandbox) openGPU() error {
	if !s.cfg.GPUs {
		return nil
	}
	if s.cfg.CheckpointDir != "" {
		return fmt.Errorf("%w: GPUs cannot be combined with checkpointing", ErrInvalidConfig)
	}
	raw, err := nvconf.HostDriverVersion()
	if err != nil {
		return fmt.Errorf("gvx: GPUs: %w", err)
	}
	abi, err := nvconf.DriverVersionFrom(raw)
	if err != nil {
		return fmt.Errorf("gvx: GPUs: host driver version %q: %w", raw, err)
	}
	if s.cfg.GPUDriverVersion != "" {
		if abi, err = nvconf.DriverVersionFrom(s.cfg.GPUDriverVersion); err != nil {
			return fmt.Errorf("%w: GPU driver version %q: %v", ErrInvalidConfig, s.cfg.GPUDriverVersion, err)
		}
	}
	capsStr := s.cfg.GPUCaps
	if capsStr == "" {
		capsStr = defaultGPUCaps
	}
	caps, all, err := nvconf.DriverCapsFromString(capsStr)
	if err != nil {
		return fmt.Errorf("%w: GPU capabilities %q: %v", ErrInvalidConfig, capsStr, err)
	}
	if all {
		caps |= nvconf.AllContainerDriverCaps
	}
	host, err := nvconf.GetHostSettings(nvconf.HostSettingsOptions{})
	if err != nil {
		return fmt.Errorf("gvx: GPUs: %w", err)
	}
	entries, err := os.ReadDir("/dev")
	if err != nil {
		return fmt.Errorf("gvx: GPUs: list /dev: %w", err)
	}
	var minors []uint32
	for _, e := range entries {
		if m := nvidiaMinorName.FindStringSubmatch(e.Name()); m != nil {
			n, err := strconv.ParseUint(m[1], 10, 32)
			if err == nil && n <= nvgpu.NV_MINOR_DEVICE_NUMBER_REGULAR_MAX {
				minors = append(minors, uint32(n))
			}
		}
	}
	if len(minors) == 0 {
		return fmt.Errorf("gvx: GPUs: no /dev/nvidia<N> device on the host")
	}
	sort.Slice(minors, func(i, j int) bool { return minors[i] < minors[j] })
	fd, err := unix.Open("/dev", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("gvx: GPUs: open /dev: %w", err)
	}
	nvproxy.Init()
	nvproxy.HostDevDirFD = fd
	s.gpu = &gpuState{devDir: os.NewFile(uintptr(fd), "/dev"), abi: abi, caps: caps, host: host, minors: minors}
	if s.cfg.Warnings != nil {
		fmt.Fprintf(s.cfg.Warnings, "gvx: GPUs: host driver %s, nvproxy ABI %s, capabilities %s, devices %v\n", raw, abi, caps, minors)
	}
	return nil
}

// closeGPU releases the host /dev descriptor.
func (s *Sandbox) closeGPU() {
	if s.gpu != nil && s.gpu.devDir != nil {
		nvproxy.HostDevDirFD = -1
		s.gpu.devDir.Close()
		s.gpu.devDir = nil
	}
}

// gpuDevicePaths lists the host device files that nvproxy opens.
func (g *gpuState) devicePaths() []string {
	paths := []string{"/dev/nvidiactl", "/dev/nvidia-uvm"}
	if g.caps&nvconf.CapProfiling != 0 {
		paths = append(paths, "/dev/nvidia-uvm-tools")
	}
	for _, m := range g.minors {
		paths = append(paths, fmt.Sprintf("/dev/nvidia%d", m))
	}
	return paths
}

// gpuHostMounts allows the NVIDIA device files through the lockdown.
func (s *Sandbox) gpuHostMounts() []hostlockdown.HostMount {
	if s.gpu == nil {
		return nil
	}
	var list []hostlockdown.HostMount
	for _, p := range s.gpu.devicePaths() {
		if _, err := os.Stat(p); err == nil {
			list = append(list, hostlockdown.HostMount{Path: p, Device: true})
		}
	}
	return list
}

// gpuSeccomp enables the nvproxy ioctl and mmap rules and the opens relative
// to the pinned /dev descriptor.
func (s *Sandbox) gpuSeccomp(opt *config.Options) seccomp.SyscallRules {
	rules := seccomp.NewSyscallRules()
	if s.gpu == nil {
		return rules
	}
	opt.NVProxy = true
	opt.NVProxyCaps = s.gpu.caps
	rules.Add(unix.SYS_OPENAT, seccomp.PerArg{
		seccomp.EqualTo(s.gpu.devDir.Fd()),
		seccomp.AnyValue{},
		seccomp.AnyValue{},
		seccomp.AnyValue{},
	})
	return rules
}

// registerGPU registers the nvproxy devices in the guest kernel.
func (s *Sandbox) registerGPU(k *kernel.Kernel) error {
	if s.gpu == nil {
		return nil
	}
	k.NvidiaDriverVersion = s.gpu.abi
	info, err := nvproxy.Register(k.VFS(), &nvproxy.Options{
		DriverVersion:          s.gpu.abi,
		AllowUnsupportedDriver: s.cfg.GPUDriverVersion != "",
		DriverCaps:             s.gpu.caps,
		HostSettings:           s.gpu.host,
	})
	if err != nil {
		return fmt.Errorf("gvx: GPUs: %w (pass a supported --gpu-driver-version to try a close ABI)", err)
	}
	s.gpu.devInfo = info
	return nil
}

// createGPUDeviceFiles creates the NVIDIA device files in the guest /dev.
func (s *Sandbox) createGPUDeviceFiles(ctx gvcontext.Context, vfsObj *vfs.VirtualFilesystem, creds *auth.Credentials, root vfs.VirtualDentry) error {
	if s.gpu == nil || s.gpu.devInfo == nil {
		return nil
	}
	type node struct {
		path         string
		major, minor uint32
	}
	nodes := []node{
		{"/dev/nvidiactl", nvgpu.NV_MAJOR_DEVICE_NUMBER, nvgpu.NV_MINOR_DEVICE_NUMBER_CONTROL_DEVICE},
		{"/dev/nvidia-uvm", s.gpu.devInfo.UVMDevMajor, nvgpu.NVIDIA_UVM_PRIMARY_MINOR_NUMBER},
	}
	if s.gpu.devInfo.HaveUVMTools {
		nodes = append(nodes, node{"/dev/nvidia-uvm-tools", s.gpu.devInfo.UVMDevMajor, nvgpu.NVIDIA_UVM_TOOLS_MINOR_NUMBER})
	}
	for _, m := range s.gpu.minors {
		nodes = append(nodes, node{fmt.Sprintf("/dev/nvidia%d", m), nvgpu.NV_MAJOR_DEVICE_NUMBER, m})
	}
	for _, n := range nodes {
		if err := dev.CreateDeviceFile(ctx, vfsObj, creds, root, n.path, n.major, n.minor, linux.ModeCharacterDevice|0o666, nil, nil); err != nil {
			return fmt.Errorf("gvx: GPUs: %w", err)
		}
	}
	return nil
}
