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
	"fmt"
	"io"
	"sort"
	"strings"

	"gvisor.dev/gvisor/pkg/gpusched/gcgroup"
)

// metricGroup is one sandbox's memory state on one device, for metering.
type metricGroup struct {
	device string
	g      gcgroup.Group
}

// snapshotMetrics copies the per-device, per-sandbox memory state under the
// server lock, so the caller can write it out without holding the lock (and
// without blocking the scheduler on a slow metrics reader).
func (s *Server) snapshotMetrics() []metricGroup {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []metricGroup
	for d, ctrl := range s.controllers {
		dev := fmt.Sprintf("%d", int(d))
		for _, g := range ctrl.Groups() {
			out = append(out, metricGroup{device: dev, g: g})
		}
	}
	return out
}

// WriteMetrics writes the per-sandbox GPU memory metrics in Prometheus text
// exposition format. These are the only accurate per-tenant GPU-memory figures
// for managed memory: nvidia-smi does not attribute CUDA unified-memory pages
// per process, but the scheduler sees each sandbox's resident/swapped bytes.
func (s *Server) WriteMetrics(w io.Writer) {
	writeGroupMetrics(w, s.snapshotMetrics())
}

// gauge is one exported metric and how to read it from a Group.
type gauge struct {
	name string
	help string
	val  func(gcgroup.Group) uint64
}

var memGauges = []gauge{
	{"midori_gpu_mem_pinned_bytes", "Device-resident pinned (non-pageable) bytes.", func(g gcgroup.Group) uint64 { return g.Pinned }},
	{"midori_gpu_mem_managed_resident_bytes", "Device-resident managed (CUDA unified) bytes.", func(g gcgroup.Group) uint64 { return g.ManagedResident }},
	{"midori_gpu_mem_managed_swapped_bytes", "Managed bytes currently paged to host.", func(g gcgroup.Group) uint64 { return g.ManagedSwapped }},
	{"midori_gpu_mem_demand_bytes", "Bytes the sandbox is blocked trying to allocate.", func(g gcgroup.Group) uint64 { return g.Demand }},
	{"midori_gpu_mem_pinned_cap_bytes", "Hard pinned device-memory cap in bytes (0 = none).", func(g gcgroup.Group) uint64 { return g.PinnedCap }},
	{"midori_gpu_mem_managed_cap_bytes", "Managed residency cap in bytes (0 = none).", func(g gcgroup.Group) uint64 { return g.ManagedCap }},
	{"midori_gpu_mem_managed_floor_bytes", "Protected managed working set in bytes (evicted last).", func(g gcgroup.Group) uint64 { return g.ManagedFloor }},
}

// writeGroupMetrics writes the exposition for a snapshot. Split out from
// WriteMetrics so it can be tested without a running server.
func writeGroupMetrics(w io.Writer, groups []metricGroup) {
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].device != groups[j].device {
			return groups[i].device < groups[j].device
		}
		return groups[i].g.ID < groups[j].g.ID
	})
	for _, m := range memGauges {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n", m.name, m.help, m.name)
		for _, mg := range groups {
			fmt.Fprintf(w, "%s%s %d\n", m.name, labels(mg), m.val(mg.g))
		}
	}
	fmt.Fprintf(w, "# HELP midori_gpu_mem_tier Service class (0=best-effort, 1=standard, 2=reserved).\n# TYPE midori_gpu_mem_tier gauge\n")
	for _, mg := range groups {
		fmt.Fprintf(w, "midori_gpu_mem_tier%s %d\n", labels(mg), int(mg.g.Tier))
	}
}

// labels renders the {tenant,id,device} label set for a group.
func labels(mg metricGroup) string {
	return fmt.Sprintf("{tenant=\"%s\",id=\"%s\",device=\"%s\"}", escapeLabel(mg.g.Tenant), escapeLabel(mg.g.ID), escapeLabel(mg.device))
}

// escapeLabel escapes a Prometheus label value: backslash, double-quote, newline.
func escapeLabel(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	return s
}
