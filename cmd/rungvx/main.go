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

// Binary rungvx is the standalone pure-Go CLI runner for gvx.
package main

import (
	"fmt"
	"os"
	"runtime/pprof"

	"z.gfire.dev/gvx/pkg/rungvx"
)

// cpuProfileEnv names a file prefix for a Go CPU profile of the whole rungvx
// process, which runs the Sentry. The profile goes to <prefix>.<pid>. The file
// is created before the sandbox locks down host file creation.
const cpuProfileEnv = "GVX_CPUPROFILE"

func main() {
	stop := startCPUProfile(os.Getenv(cpuProfileEnv))
	code := rungvx.Main(os.Args[1:])
	stop()
	os.Exit(code)
}

func startCPUProfile(prefix string) func() {
	if prefix == "" {
		return func() {}
	}
	f, err := os.Create(fmt.Sprintf("%s.%d", prefix, os.Getpid()))
	if err != nil {
		fmt.Fprintf(os.Stderr, "rungvx: %s: %v\n", cpuProfileEnv, err)
		return func() {}
	}
	if err := pprof.StartCPUProfile(f); err != nil {
		fmt.Fprintf(os.Stderr, "rungvx: %s: %v\n", cpuProfileEnv, err)
		f.Close()
		return func() {}
	}
	return func() {
		pprof.StopCPUProfile()
		f.Close()
	}
}
