// Eval only, not for upstream: GVX_PROFILE=<prefix> writes Go profiles of the
// whole rungvx process to <prefix>.cpu, <prefix>.block and <prefix>.mutex.
// Run with -lockdown=false, as the host lockdown may refuse the profiler.

package main

import (
	"fmt"
	"os"
	"runtime"
	"runtime/pprof"
)

func startProfile() func() {
	prefix := os.Getenv("GVX_PROFILE")
	if prefix == "" {
		return func() {}
	}
	cpu, err := os.Create(prefix + ".cpu")
	if err != nil {
		fmt.Fprintln(os.Stderr, "GVX_PROFILE:", err)
		return func() {}
	}
	if err := pprof.StartCPUProfile(cpu); err != nil {
		fmt.Fprintln(os.Stderr, "GVX_PROFILE:", err)
	}
	// Every blocking event of 10 µs or more, and every mutex contention.
	runtime.SetBlockProfileRate(10000)
	runtime.SetMutexProfileFraction(1)
	return func() {
		pprof.StopCPUProfile()
		cpu.Close()
		for _, name := range []string{"block", "mutex"} {
			f, err := os.Create(prefix + "." + name)
			if err != nil {
				fmt.Fprintln(os.Stderr, "GVX_PROFILE:", err)
				continue
			}
			pprof.Lookup(name).WriteTo(f, 0)
			f.Close()
		}
	}
}
