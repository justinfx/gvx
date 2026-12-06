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

import (
	"fmt"
	"os"
	"testing"
	"time"

	"z.gfire.dev/gvx/pkg/abi/linux"
)

// createN creates n empty files d/f0000.. through the VFS.
func (e *env) createN(dir string, from, n int) {
	e.t.Helper()
	for i := from; i < from+n; i++ {
		fd, err := e.open(fmt.Sprintf("%s/f%04d", dir, i), linux.O_CREAT|linux.O_WRONLY, 0o644)
		if err != nil {
			e.t.Fatalf("create %d: %v", i, err)
		}
		fd.DecRef(e.ctx)
	}
}

// TestCreateAndUnlinkSkipParentRevalidation checks that a guest create or
// unlink in a directory does not force a host lookup of that directory on the
// next walk through it.
func TestCreateAndUnlinkSkipParentRevalidation(t *testing.T) {
	e, ch, _ := newCountEnv(t)
	e.mustMkdir("d")
	e.createN("d", 0, 2)
	const n = 10

	ch.reset()
	e.createN("d", 2, n)
	if got := ch.got("lstatAt"); got > 2*n {
		t.Errorf("%d creates made %d lstatAt calls, want at most %d (no parent lookup): %s", n, got, 2*n, ch.dump())
	}

	ch.reset()
	for i := 2; i < 2+n; i++ {
		if err := e.unlink(fmt.Sprintf("d/f%04d", i)); err != nil {
			t.Fatalf("unlink %d: %v", i, err)
		}
	}
	if got := ch.got("lstatAt"); got > n {
		t.Errorf("%d unlinks made %d lstatAt calls, want at most %d (no parent lookup): %s", n, got, n, ch.dump())
	}
}

// TestParentStatAfterCreateSeesNewTimes checks that the parent directory's own
// attributes still refresh after a guest create, so its mtime is current.
func TestParentStatAfterCreateSeesNewTimes(t *testing.T) {
	e := newEnv(t)
	e.mustMkdir("d")
	old := time.Unix(1_000_000, 0)
	if err := os.Chtimes(e.host("d"), old, old); err != nil {
		t.Fatal(err)
	}
	// Let the guest cache of d expire, so it rereads the old mtime.
	time.Sleep(cacheTTL + 100*time.Millisecond)
	before := e.mustStat("d")
	if before.Mtime.Sec != old.Unix() {
		t.Fatalf("mtime before = %d, want %d", before.Mtime.Sec, old.Unix())
	}
	e.createN("d", 0, 1)
	after := e.mustStat("d")
	if after.Mtime.Sec == old.Unix() {
		t.Fatalf("parent mtime after create = %d, still the old value", after.Mtime.Sec)
	}
}

// TestUnlinkOfStaleEntryLooksUpOnce checks that unlink reuses the host entry
// that the VFS lookup of a stale name just read, instead of reading it again.
func TestUnlinkOfStaleEntryLooksUpOnce(t *testing.T) {
	e, ch, clock := newCountEnv(t)
	if !e.ws.plainNames() {
		t.Skip("the volume folds case or keeps name state; unlink keeps its second lookup")
	}
	e.mustMkdir("d")
	const n = 10
	e.createN("d", 0, n)
	clock.advance(2 * cacheTTL)
	// Refresh d so that only the names are stale.
	e.mustStat("d")
	ch.reset()
	for i := 0; i < n; i++ {
		if err := e.unlink(fmt.Sprintf("d/f%04d", i)); err != nil {
			t.Fatalf("unlink %d: %v", i, err)
		}
	}
	if got := ch.got("lstatAt"); got != n {
		t.Errorf("%d unlinks of stale names made %d lstatAt calls, want %d: %s", n, got, n, ch.dump())
	}
	for i := 0; i < n; i++ {
		if _, err := os.Lstat(e.host(fmt.Sprintf("d/f%04d", i))); !os.IsNotExist(err) {
			t.Errorf("host d/f%04d after unlink: %v, want not exist", i, err)
		}
	}
}
