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

import "testing"

func TestParseMetadataMode(t *testing.T) {
	for _, tc := range []struct {
		in   MetadataMode
		want MetadataMode
		bad  bool
	}{
		{"", MetadataVirtual, false},
		{"virtual", MetadataVirtual, false},
		{"host", MetadataHost, false},
		{"HOST", "", true},
		{"bogus", "", true},
	} {
		got, err := parseMetadataMode(tc.in)
		if (err != nil) != tc.bad || got != tc.want {
			t.Errorf("parseMetadataMode(%q) = %q, %v; want %q, bad=%v", tc.in, got, err, tc.want, tc.bad)
		}
	}
}
