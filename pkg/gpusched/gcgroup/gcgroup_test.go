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

package gcgroup

import (
	"testing"

	"gvisor.dev/gvisor/pkg/gpusched/memsched"
)

func find(ds []Directive, id string) Directive {
	for _, d := range ds {
		if d.ID == id {
			return d
		}
	}
	return Directive{ID: "<missing>"}
}

func TestNoPressureAllActive(t *testing.T) {
	c := New(1000)
	c.Admit(&Group{ID: "a", Weight: 100})
	c.Admit(&Group{ID: "b", Weight: 100})
	c.ReportMemory("a", 0, 300, 0)
	c.ReportMemory("b", 0, 300, 0) // device 600 <= 1000
	for _, id := range []string{"a", "b"} {
		d := find(c.Plan(), id)
		if d.State != Unlimited || d.Compute != ComputeActive || d.Weight != 100 || d.EvictBytes != 0 || d.SwapIn {
			t.Fatalf("%s: want unlimited/active/weight100/no-evict, got %+v", id, d)
		}
	}
}

func TestMemoryLimitedKeepsCompute(t *testing.T) {
	c := New(1000)
	c.Admit(&Group{ID: "a", Weight: 100})
	c.Admit(&Group{ID: "b", Weight: 100})
	c.ReportMemory("a", 0, 600, 0)
	c.ReportMemory("b", 0, 600, 0) // device 1200 > 1000 -> 200 evicted above floor
	plan := c.Plan()
	// Equal weights, both 100 above their 500 share: each gives 100 toward it
	// (memsched converges to the fair split rather than taking all 200 from one).
	for _, id := range []string{"a", "b"} {
		d := find(plan, id)
		if d.State != MemoryLimited || d.Compute != ComputeActive || d.Weight != 100 || d.EvictBytes != 100 {
			t.Fatalf("%s: giving up cold cache toward its share should stay active with 100 evicted, got %+v", id, d)
		}
	}
}

// TestSwapInHeldBackUnderPressure: with swap-in slack, a running sandbox with
// swapped pages is not told to restore them while it is being squeezed or while
// the device lacks room, only once there is slack below the pressure threshold.
func TestSwapInHeldBackUnderPressure(t *testing.T) {
	c := New(1000)
	c.SetConvergence(0, 0, 200)
	c.Admit(&Group{ID: "a", Weight: 100})
	c.Admit(&Group{ID: "b", Weight: 100})
	c.ReportMemory("a", 0, 400, 0)
	c.ReportMemory("b", 0, 500, 300) // swapped pages; device 900: slack 100 < 200
	if b := find(c.Plan(), "b"); b.SwapIn || b.EvictBytes != 0 {
		t.Fatalf("b: no room to restore into, swap-in should be held back, got %+v", b)
	}
	c.ReportMemory("b", 0, 650, 150) // device 1050: b being evicted
	if b := find(c.Plan(), "b"); b.SwapIn {
		t.Fatalf("b: being squeezed, must not be released in the same period, got %+v", b)
	}
	c.ReportMemory("b", 0, 300, 150) // device 700: slack 300 >= 200
	if b := find(c.Plan(), "b"); !b.SwapIn {
		t.Fatalf("b: room to restore into, should swap in, got %+v", b)
	}
	// Without slack configured, the old opportunistic behaviour is kept.
	c.SetConvergence(0, 0, 0)
	c.ReportMemory("b", 0, 500, 300)
	if b := find(c.Plan(), "b"); !b.SwapIn {
		t.Fatalf("b: slack 0 keeps opportunistic swap-in, got %+v", b)
	}
}

func TestDemandPreemptsLowTierNeighbour(t *testing.T) {
	c := New(1000)
	c.Admit(&Group{ID: "hp", Weight: 200, Tier: memsched.Reserved})
	c.Admit(&Group{ID: "lp", Weight: 100, Tier: memsched.BestEffort})
	c.ReportMemory("hp", 0, 500, 0)
	c.ReportMemory("lp", 0, 400, 0) // device 900, only 100 headroom
	c.ReportDemand("hp", 300)       // hp wants 300 more than fits
	plan := c.Plan()

	lp := find(plan, "lp")
	if lp.State != Preempted || lp.Compute != ComputeDetached || lp.Weight != 0 || lp.EvictBytes != 400 {
		t.Fatalf("lp should be preempted+detached+fully-evicted, got %+v", lp)
	}
	hp := find(plan, "hp")
	if hp.State == Preempted || hp.Compute != ComputeActive || hp.Weight != 200 {
		t.Fatalf("hp (the demander) must keep running, got %+v", hp)
	}
}

func TestSwappedOutBelowFloorDetaches(t *testing.T) {
	c := New(1000)
	c.Admit(&Group{ID: "a", Weight: 100, ManagedFloor: 300})
	// Its working set is not resident (100 < floor 300), 250 on host.
	c.ReportMemory("a", 0, 100, 250)
	// The floor-based signal must persist before it detaches, so a one-period spike
	// cannot stop a running tenant: not detached until it has held for the threshold.
	for i := 0; i < preemptPersistPeriods-1; i++ {
		if a := find(c.Plan(), "a"); a.Compute == ComputeDetached {
			t.Fatalf("detached after %d period(s), before the persistence threshold: %+v", i+1, a)
		}
	}
	a := find(c.Plan(), "a")
	if a.State != Preempted || a.Compute != ComputeDetached || a.Weight != 0 || !a.SwapIn {
		t.Fatalf("a swapped out for %d periods should detach + swap-in, got %+v", preemptPersistPeriods, a)
	}
}

func TestRecoveryReattachesOnlyWhenResident(t *testing.T) {
	c := New(1000)
	c.Admit(&Group{ID: "a", Weight: 100, ManagedFloor: 300})
	c.ReportMemory("a", 0, 100, 250) // swapped out
	// Hold the swapped-out signal past the persistence threshold so it detaches.
	var d Directive
	for i := 0; i < preemptPersistPeriods; i++ {
		d = find(c.Plan(), "a")
	}
	if d.State != Preempted || d.Compute != ComputeDetached {
		t.Fatalf("precondition: a should be preempted after %d periods, got %+v", preemptPersistPeriods, d)
	}
	// Still recovering: resident below floor -> stays detached.
	c.ReportMemory("a", 0, 200, 150)
	if d := find(c.Plan(), "a"); d.State != Preempted || d.Compute != ComputeDetached || !d.SwapIn {
		t.Fatalf("mid-recovery a should stay detached + swap-in, got %+v", d)
	}
	// Working set back -> reattach.
	c.ReportMemory("a", 0, 300, 0)
	if d := find(c.Plan(), "a"); d.State != Unlimited || d.Compute != ComputeActive || d.Weight != 100 || d.SwapIn {
		t.Fatalf("recovered a should be active again, got %+v", d)
	}
}

func TestAdmitDelegatesToMemsched(t *testing.T) {
	c := New(1000)
	if err := c.Admit(&Group{ID: "a", PinnedCap: 400, ManagedFloor: 100}); err != nil {
		t.Fatalf("admit a: %v", err)
	}
	if err := c.Admit(&Group{ID: "b", PinnedCap: 400, ManagedFloor: 100}); err != nil {
		t.Fatalf("admit b: %v", err)
	}
	if err := c.Admit(&Group{ID: "c", PinnedCap: 100, ManagedFloor: 100}); err == nil {
		t.Fatalf("admit c should exceed physical (pinned caps + floors), got nil")
	}
}
