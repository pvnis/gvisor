// Copyright 2024 The gVisor Authors.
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

package gpusched

import (
	"strings"
	"testing"

	"gvisor.dev/gvisor/pkg/gpusched/gcgroup"
)

func TestWriteGroupMetrics(t *testing.T) {
	groups := []metricGroup{
		{device: "0", g: gcgroup.Group{ID: "pin1", Tenant: "tenant-a", PinnedCap: 16 << 30, Pinned: 8 << 30, Tier: 2}},
		{device: "1", g: gcgroup.Group{ID: "man1", Tenant: "tenant-b", ManagedCap: 20 << 30, ManagedFloor: 4 << 30, ManagedResident: 18 << 30, ManagedSwapped: 2 << 30, Demand: 1 << 30, Tier: 1}},
	}
	var sb strings.Builder
	writeGroupMetrics(&sb, groups)
	out := sb.String()

	want := []string{
		`# TYPE midori_gpu_mem_pinned_bytes gauge`,
		`midori_gpu_mem_pinned_bytes{tenant="tenant-a",id="pin1",device="0"} 8589934592`,
		`midori_gpu_mem_pinned_cap_bytes{tenant="tenant-a",id="pin1",device="0"} 17179869184`,
		`midori_gpu_mem_managed_resident_bytes{tenant="tenant-b",id="man1",device="1"} 19327352832`,
		`midori_gpu_mem_managed_swapped_bytes{tenant="tenant-b",id="man1",device="1"} 2147483648`,
		`midori_gpu_mem_managed_cap_bytes{tenant="tenant-b",id="man1",device="1"} 21474836480`,
		`midori_gpu_mem_managed_floor_bytes{tenant="tenant-b",id="man1",device="1"} 4294967296`,
		`midori_gpu_mem_demand_bytes{tenant="tenant-b",id="man1",device="1"} 1073741824`,
		`midori_gpu_mem_tier{tenant="tenant-a",id="pin1",device="0"} 2`,
		`midori_gpu_mem_tier{tenant="tenant-b",id="man1",device="1"} 1`,
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("metrics output missing line:\n  %s\ngot:\n%s", w, out)
		}
	}
	// Each HELP/TYPE header should appear exactly once.
	if n := strings.Count(out, "# TYPE midori_gpu_mem_pinned_bytes gauge"); n != 1 {
		t.Errorf("pinned_bytes TYPE header appeared %d times, want 1", n)
	}
}

func TestEscapeLabel(t *testing.T) {
	if got := escapeLabel(`a"b\c` + "\n"); got != `a\"b\\c\n` {
		t.Errorf("escapeLabel = %q", got)
	}
}
