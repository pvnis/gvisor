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

// Package memsched is the broker's two-class GPU memory scheduler: the cross-
// container brain of the Explicit GPU Memory Model (GVM / Liu et al., ASPLOS
// '27). One Manager per physical GPU decides how its memory is shared between
// the sandboxes on it.
//
// Each sandbox runs pinned memory (hard-capped, never paged — memKindVRAM in
// nvproxy) and managed memory (overcommittable, paged to host — memKindUVMVA).
// nvproxy enforces each sandbox's own caps and reports its usage; this package
// is the policy that spans sandboxes, which a single per-sandbox memAccount
// cannot do. It is pure policy + accounting: it never touches GPU memory.
//
// Report-driven: the gpu-scheduler feeds Report() the managed residency nvproxy
// sends over the wire (see OVERCOMMIT.md), then calls Plan() to get the set of
// per-sandbox evict(bytes) directives that would bring the GPU back within
// physical memory. The scheduler sends those directives back to the sandboxes,
// which enact them (ask the app to release via the notification FD, else migrate
// managed pages to host) and report their new residency, closing the loop.
//
// Admission: Admit() enforces that the sum of pinned caps plus protected managed
// floors fits physical GPU memory (managed caps may overcommit). Eviction order,
// applied by Plan() in sequence:
//
//  1. a container over its managed cap -> back to cap, regardless of tier;
//  2. device-wide pressure -> above the protected floor, lowest tier first;
//  3. within a tier, toward weighted fair share: from containers above their share
//     (beyond a convergence band), furthest first, never below the share; then
//     in proportion to what each holds above its floor;
//  4. at/below the floor -> evicted last, best-effort.
//
// It is the Go analog of the tested Python reference
// (experiments/explicit-memory/memmodel.py in the midori repo), and a sibling of
// the whole-model residency.Manager (one FREE-handler strategy a sandbox may
// use). All sizes are in bytes.
package memsched

import (
	"fmt"
	"math"
	"sort"
	"sync"
)

// Tier is a service class. A lower value is evicted first under device-wide
// pressure.
type Tier int

const (
	// BestEffort memory is the first evicted and the cheapest.
	BestEffort Tier = iota
	// Standard is the default service class.
	Standard
	// Reserved memory is the last evicted.
	Reserved
)

// Container is one sandbox's memory contract and last-reported usage on a GPU.
type Container struct {
	Name   string
	Tenant string

	// PinnedCap is the hard ceiling on pinned (device) memory; ManagedCap the
	// ceiling on managed memory, which may exceed the device share. ManagedFloor
	// is the managed working set protected from eviction by neighbours. Tier and
	// Weight order eviction. These come from admission.
	PinnedCap    uint64
	ManagedCap   uint64
	ManagedFloor uint64
	Tier         Tier
	Weight       float64

	// PinnedUsed and ManagedResident are the sandbox's last reported usage.
	PinnedUsed      uint64
	ManagedResident uint64
}

// Evict is a directive to reclaim Bytes of managed memory from a container. Step
// records which eviction rule produced it (1, 2, or 4), for logging and tests.
type Evict struct {
	Container string
	Bytes     uint64
	Step      int
}

// Manager is the memory scheduler for one physical GPU.
type Manager struct {
	mu       sync.Mutex
	physical uint64
	c        map[string]*Container

	// headroomPerContainer is device memory reserved per admitted container in
	// Plan's pressure threshold, for a context's device footprint beyond the bytes
	// the sandbox reports (CUDA context + libraries) plus a report-skew buffer.
	// Without it, device-pressure eviction fires only when honest reports exceed
	// physical exactly, which barely happens on real hardware. Zero by default (so
	// the algorithm tests are unaffected); the production path sets it via
	// SetHeadroomPerContainer. Tunable.
	headroomPerContainer uint64

	// convergenceBand is how far above its weighted fair share a container must be
	// before device-pressure eviction (step 2) takes from it toward that share. It
	// keeps report jitter around the share from flipping the victim each period.
	// Zero by default; the production path sets it via SetConvergence.
	convergenceBand uint64

	// capTrimTolerance is how far over its own managed cap a container may be
	// reported before step 1 trims it back to the cap. With kernel gmem the cap is
	// already enforced by the kernel, and the transient overshoot it allows would
	// otherwise draw a small step-1 trim nearly every period. Zero by default.
	capTrimTolerance uint64
}

// New returns a Manager for a GPU with physical bytes of memory.
func New(physical uint64) *Manager {
	return &Manager{physical: physical, c: make(map[string]*Container)}
}

// SetHeadroomPerContainer sets the per-container device headroom reserved below
// physical in Plan (see the field). The production path configures it; it defaults
// to zero, which the algorithm tests rely on.
func (m *Manager) SetHeadroomPerContainer(bytes uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.headroomPerContainer = bytes
}

// SetConvergence sets the fair-share convergence band and the step-1 cap-trim
// tolerance (see the fields). The production path configures both; they default to
// zero, which the algorithm tests rely on.
func (m *Manager) SetConvergence(band, capTrimTolerance uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.convergenceBand = band
	m.capTrimTolerance = capTrimTolerance
}

// Slack returns how far the reported device residency is below Plan's pressure
// threshold (physical minus the per-container headroom), or zero if it is at or
// above it. A caller uses it to hold back swap-in until there is room for it, so
// a container squeezed under pressure is not released straight back into it.
func (m *Manager) Slack() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, r := m.thresholdLocked(), m.deviceResidentLocked()
	if r >= t {
		return 0
	}
	return t - r
}

// thresholdLocked is the device-pressure threshold: physical minus the
// per-container headroom for every admitted container.
//
// Preconditions: m.mu must be locked.
func (m *Manager) thresholdLocked() uint64 {
	h := uint64(len(m.c)) * m.headroomPerContainer
	if h >= m.physical {
		return 0
	}
	return m.physical - h
}

// Admit adds c to the GPU if the sum of all pinned caps plus protected managed
// floors still fits physical memory, and returns an error having changed nothing
// otherwise. Managed caps are not reserved and may overcommit.
func (m *Manager) Admit(c *Container) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var pinned, floor uint64
	for _, x := range m.c {
		if x.Name == c.Name {
			continue
		}
		pinned += x.PinnedCap
		floor += x.ManagedFloor
	}
	pinned += c.PinnedCap
	floor += c.ManagedFloor
	if pinned+floor > m.physical {
		return fmt.Errorf("memsched: admit %q: pinned caps + floors (%d bytes) exceed physical (%d bytes)", c.Name, pinned+floor, m.physical)
	}
	cp := *c
	m.c[c.Name] = &cp
	return nil
}

// Remove drops a container from the GPU.
func (m *Manager) Remove(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.c, name)
}

// Report updates a container's last-reported usage from a MemReport. Unknown
// containers are ignored.
func (m *Manager) Report(name string, pinnedUsed, managedResident uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.c[name]; ok {
		c.PinnedUsed = pinnedUsed
		c.ManagedResident = managedResident
	}
}

// DeviceResident returns the bytes currently resident on the GPU across all
// sandboxes: pinned plus managed.
func (m *Manager) DeviceResident() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deviceResidentLocked()
}

// Physical returns the GPU's physical memory in bytes.
func (m *Manager) Physical() uint64 {
	return m.physical
}

// Preconditions: m.mu must be locked.
func (m *Manager) deviceResidentLocked() uint64 {
	var r uint64
	for _, c := range m.c {
		r += c.PinnedUsed + c.ManagedResident
	}
	return r
}

// Plan returns the evict directives that would bring the GPU within physical
// memory, in the order the eviction rules are applied. It is a pure function of
// the current reported state and changes nothing: the scheduler sends the
// directives to the sandboxes, which enact them and report back. An empty result
// means the GPU already fits.
func (m *Manager) Plan() []Evict {
	m.mu.Lock()
	defer m.mu.Unlock()

	// res is the working managed residency the plan reduces as it evicts; pinned
	// memory is never evicted, so only managed moves.
	res := make(map[string]uint64, len(m.c))
	var device, pinnedTotal, floorTotal, weightTotal float64
	for _, c := range m.c {
		res[c.Name] = c.ManagedResident
		device += float64(c.PinnedUsed + c.ManagedResident)
		pinnedTotal += float64(c.PinnedUsed)
		floorTotal += float64(c.ManagedFloor)
		weightTotal += weightOr1(c.Weight)
	}
	// The pressure threshold is physical minus a per-container headroom (see
	// headroomPerContainer), so device-pressure eviction (steps 2-4) can fire as the
	// honest reports approach usable rather than only when they exceed physical
	// exactly. Admit still uses full physical for the hard-cap invariant.
	physical := float64(m.thresholdLocked())

	var plan []Evict
	evict := func(c *Container, bytes uint64, step int) {
		if bytes > res[c.Name] {
			bytes = res[c.Name]
		}
		if bytes == 0 {
			return
		}
		res[c.Name] -= bytes
		device -= float64(bytes)
		plan = append(plan, Evict{Container: c.Name, Bytes: bytes, Step: step})
	}

	// Step 1: a container over its managed cap is trimmed back to it, regardless
	// of tier and of whether the GPU as a whole is under pressure. A zero cap
	// means no cap. Overshoot within capTrimTolerance is left alone.
	for _, c := range m.names() {
		if c.ManagedCap != 0 && res[c.Name] > c.ManagedCap+m.capTrimTolerance {
			evict(c, res[c.Name]-c.ManagedCap, 1)
		}
	}

	// Steps 2-4: device-wide pressure. First reclaim down to protected floors
	// (step 2, ordered by step 3); then, only if that is not enough, below the
	// floors (step 4), best-effort and last.
	pool := physical - pinnedTotal - floorTotal
	if pool < 0 {
		pool = 0
	}
	share := func(c *Container) float64 {
		return math.Max(fairShare(c, weightTotal, pool), float64(c.ManagedFloor))
	}

	// Step 2, tier by tier from the lowest, so a lower tier still gives everything
	// above its floors before a higher tier gives anything (step 3's ordering).
	// Within a tier:
	//
	//  (a) take only from containers more than convergenceBand above their weighted
	//      fair share, and only down to that share, furthest above first. Never
	//      pushing a container below its share while another is above its own is
	//      what lets the split converge: greedily taking the whole shortfall from
	//      whoever is highest pushes it below its neighbour, which is then highest
	//      next period, and the victim alternates every period.
	//  (b) if that is not enough, take the rest from the tier's containers in
	//      proportion to what each holds above its floor, rather than all from
	//      one, for the same reason.
	for _, tier := range m.tiers() {
		if device <= physical {
			break
		}
		members := m.inTier(tier)
		for device > physical {
			var best *Container
			var bestOver float64
			for _, c := range members {
				over := float64(res[c.Name]) - share(c)
				if over > float64(m.convergenceBand) && over > bestOver {
					best, bestOver = c, over
				}
			}
			if best == nil {
				break
			}
			amt := uint64(math.Min(device-physical, bestOver))
			if amt == 0 {
				break // under a byte left to give: let (b) take the remainder
			}
			evict(best, amt, 2)
		}
		if device > physical {
			m.evictProportionally(members, res, &device, physical, evict)
		}
	}

	// Step 4: below the protected floors, best-effort and last.
	for device > physical {
		var cands []*Container
		for _, c := range m.names() {
			if res[c.Name] > 0 {
				cands = append(cands, c)
			}
		}
		if len(cands) == 0 {
			break
		}
		sort.SliceStable(cands, func(i, j int) bool {
			a, b := cands[i], cands[j]
			if a.Tier != b.Tier {
				return a.Tier < b.Tier
			}
			return float64(res[a.Name])-fairShare(a, weightTotal, pool) > float64(res[b.Name])-fairShare(b, weightTotal, pool)
		})
		evict(cands[0], minU64(uint64(device-physical), res[cands[0].Name]), 4)
	}
	return plan
}

// evictProportionally takes device-physical bytes (or as much as there is) from
// members, each in proportion to its managed residency above its floor, as step 2.
//
// Preconditions: m.mu must be locked.
func (m *Manager) evictProportionally(members []*Container, res map[string]uint64, device *float64, physical float64, evict func(*Container, uint64, int)) {
	var above float64
	for _, c := range members {
		if r, f := res[c.Name], c.ManagedFloor; r > f {
			above += float64(r - f)
		}
	}
	if above == 0 {
		return
	}
	need := math.Min(*device-physical, above)
	for _, c := range members {
		if r, f := res[c.Name], c.ManagedFloor; r > f {
			evict(c, uint64(math.Ceil(need*float64(r-f)/above)), 2)
		}
	}
}

// tiers returns the tiers present, lowest first.
//
// Preconditions: m.mu must be locked.
func (m *Manager) tiers() []Tier {
	seen := map[Tier]bool{}
	var out []Tier
	for _, c := range m.c {
		if !seen[c.Tier] {
			seen[c.Tier] = true
			out = append(out, c.Tier)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// inTier returns the containers of one tier, in name order.
//
// Preconditions: m.mu must be locked.
func (m *Manager) inTier(t Tier) []*Container {
	var out []*Container
	for _, c := range m.names() {
		if c.Tier == t {
			out = append(out, c)
		}
	}
	return out
}

// names returns the containers in a deterministic order, so that Plan and its
// tie-breaks do not depend on map iteration order.
//
// Preconditions: m.mu must be locked.
func (m *Manager) names() []*Container {
	out := make([]*Container, 0, len(m.c))
	for _, c := range m.c {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func fairShare(c *Container, weightTotal, pool float64) float64 {
	if weightTotal == 0 {
		weightTotal = 1
	}
	return float64(c.ManagedFloor) + weightOr1(c.Weight)/weightTotal*pool
}

func weightOr1(w float64) float64 {
	if w <= 0 {
		return 1
	}
	return w
}

func minU64(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}
