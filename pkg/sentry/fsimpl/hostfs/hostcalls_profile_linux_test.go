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
	"sort"
	"strings"
	"testing"
	"time"

	"z.gfire.dev/gvx/pkg/abi/linux"
)

// TestProfileHostCallsPerOp logs the hostBackend calls that one guest create,
// lstat and unlink make, in the default and host metadata modes. It asserts
// nothing; run it with -v to read the counts. The lstat pass runs after the
// dentry cache expires, as in a benchmark that stats files created earlier.
func TestProfileHostCallsPerOp(t *testing.T) {
	if os.Getenv("GVX_PROFILE_HOSTCALLS") == "" {
		t.Skip("set GVX_PROFILE_HOSTCALLS=1 to log host calls per guest op")
	}
	const n = 50
	modes := []struct {
		name string
		// open returns the env, its call counter, and a func that expires
		// the dentry cache.
		open func(t *testing.T) (*env, *countingHost, func())
	}{
		{"default", func(t *testing.T) (*env, *countingHost, func()) {
			e, ch, clock := newCountEnv(t)
			return e, ch, func() { clock.advance(2 * cacheTTL) }
		}},
		{"metadata=host", func(t *testing.T) (*env, *countingHost, func()) {
			e, ch := newHostMetaCountEnv(t, nil)
			return e, ch, func() { time.Sleep(cacheTTL + 100*time.Millisecond) }
		}},
	}
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			e, ch, expire := m.open(t)
			e.mustMkdir("d")
			name := func(i int) string { return fmt.Sprintf("d/f%04d", i) }
			step := func(op string, fn func(i int) error) {
				ch.reset()
				for i := 0; i < n; i++ {
					if err := fn(i); err != nil {
						t.Fatalf("%s %d: %v", op, i, err)
					}
				}
				t.Logf("%-14s %-7s %s", m.name, op, perOp(ch, n))
			}
			step("create", func(i int) error {
				fd, err := e.open(name(i), linux.O_CREAT|linux.O_WRONLY, 0o644)
				if err != nil {
					return err
				}
				fd.DecRef(e.ctx)
				return nil
			})
			step("lstat", func(i int) error { _, err := e.lstat(name(i)); return err })
			expire()
			step("lstat-ttl", func(i int) error { _, err := e.lstat(name(i)); return err })
			expire()
			step("unlink", func(i int) error { return e.unlink(name(i)) })
		})
	}
}

// perOp formats the calls of ch divided by n, largest first.
func perOp(ch *countingHost, n int) string {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	names := make([]string, 0, len(ch.calls))
	for k := range ch.calls {
		names = append(names, k)
	}
	sort.Slice(names, func(i, j int) bool {
		if ch.calls[names[i]] != ch.calls[names[j]] {
			return ch.calls[names[i]] > ch.calls[names[j]]
		}
		return names[i] < names[j]
	})
	var b strings.Builder
	total := 0
	for _, k := range names {
		total += ch.calls[k]
		fmt.Fprintf(&b, " %s=%.2f", k, float64(ch.calls[k])/float64(n))
	}
	return fmt.Sprintf("total=%.2f:%s", float64(total)/float64(n), b.String())
}
