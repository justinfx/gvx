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

//go:build !windows

package hostfs

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// TestParseDirentsStatsUnknownTypeFromCache checks that a record without a
// type, as an NFSv3 listing gives, is typed by direntStat, the call that may
// answer from the client attribute cache, and that a typed record is not.
func TestParseDirentsStatsUnknownTypeFromCache(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)

	var calls []string
	orig := direntStat
	direntStat = func(dirfd int, name string) (hostInfo, error) {
		calls = append(calls, name)
		return orig(dirfd, name)
	}
	defer func() { direntStat = orig }()

	var buf []byte
	buf = appendDirent(buf, 7, unix.DT_UNKNOWN, "f")
	buf = appendDirent(buf, 8, unix.DT_UNKNOWN, "d")
	buf = appendDirent(buf, 9, unix.DT_REG, "typed")
	out, err := parseDirents(fd, buf, nil)
	if err != nil {
		t.Fatalf("parseDirents: %v", err)
	}
	if len(calls) != 2 || calls[0] != "f" || calls[1] != "d" {
		t.Errorf("direntStat calls = %q, want [f d]", calls)
	}
	want := map[string]hostKind{"f": hostKindRegular, "d": hostKindDir, "typed": hostKindRegular}
	if len(out) != len(want) {
		t.Fatalf("got %d entries %+v, want %d", len(out), out, len(want))
	}
	for _, e := range out {
		if want[e.name] != e.kind {
			t.Errorf("%s: kind %v, want %v", e.name, e.kind, want[e.name])
		}
	}
}

// appendDirent appends one getdents record to buf.
func appendDirent(buf []byte, ino uint64, typ uint8, name string) []byte {
	reclen := (int(direntNameOffset) + len(name) + 1 + 7) &^ 7
	rec := make([]byte, reclen)
	binary.NativeEndian.PutUint64(rec[direntInoOffset:], ino)
	binary.NativeEndian.PutUint16(rec[direntReclenOffset:], uint16(reclen))
	rec[direntTypeOffset] = typ
	copy(rec[direntNameOffset:], name)
	return append(buf, rec...)
}
