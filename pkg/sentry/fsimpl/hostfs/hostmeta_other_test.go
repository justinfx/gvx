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

import (
	"strings"
	"testing"
)

func TestMetadataHostRefusedOffLinux(t *testing.T) {
	ws, err := OpenWorkspaceWithOptions(t.TempDir(), OpenOptions{Metadata: MetadataHost})
	if err == nil {
		_ = ws.Close()
		t.Fatal("OpenWorkspaceWithOptions with MetadataHost succeeded off Linux")
	}
	if !strings.Contains(err.Error(), "Linux") {
		t.Errorf("error %q does not mention Linux", err)
	}
}
