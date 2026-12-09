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

package memsched

import "testing"

// evictedFrom sums the bytes a plan reclaims from one container, and reports the
// step of its last directive (0 if none).
func evictedFrom(plan []Evict, name string) (bytes uint64, lastStep int) {
	for _, e := range plan {
		if e.Container == name {
			bytes += e.Bytes
			lastStep = e.Step
		}
	}
	return bytes, lastStep
}

func report(m *Manager, name string, pinned, managed uint64) {
	m.Report(name, pinned, managed)
}

func TestAdmitPinnedPlusFloorsMustFit(t *testing.T) {
	m := New(1000)
	if err := m.Admit(&Container{Name: "a", PinnedCap: 400, ManagedFloor: 100}); err != nil {
		t.Fatalf("admit a: %v", err)
	}
	if err := m.Admit(&Container{Name: "b", PinnedCap: 400, ManagedFloor: 100}); err != nil {
		t.Fatalf("admit b (exactly fits): %v", err)
	}
	if err := m.Admit(&Container{Name: "c", PinnedCap: 100, ManagedFloor: 100}); err == nil {
		t.Fatalf("admit c should exceed physical, got nil")
	}
}

func TestAdmitManagedCapsOvercommit(t *testing.T) {
	m := New(1000)
	if err := m.Admit(&Container{Name: "a", ManagedCap: 2000}); err != nil {
		t.Fatalf("admit a: %v", err)
	}
	if err := m.Admit(&Container{Name: "b", ManagedCap: 2000}); err != nil {
		t.Fatalf("admit b (managed caps may overcommit): %v", err)
	}
}

func TestStep1OverManagedCap(t *testing.T) {
	m := New(1000)
	m.Admit(&Container{Name: "a", ManagedCap: 300})
	report(m, "a", 0, 500) // 200 over cap
	plan := m.Plan()
	b, step := evictedFrom(plan, "a")
	if b != 200 || step != 1 {
		t.Fatalf("want 200 bytes at step 1, got %d at step %d (plan %+v)", b, step, plan)
	}
}

func TestStep2LowestTierFirst(t *testing.T) {
	m := New(1000)
	m.Admit(&Container{Name: "a", Tier: Standard})
	m.Admit(&Container{Name: "b", Tier: BestEffort})
	report(m, "a", 0, 600)
	report(m, "b", 0, 600) // device 1200 > 1000
	plan := m.Plan()
	if ea, _ := evictedFrom(plan, "a"); ea != 0 {
		t.Fatalf("standard tier should be spared, evicted %d", ea)
	}
	if eb, step := evictedFrom(plan, "b"); eb != 200 || step != 2 {
		t.Fatalf("best-effort should give 200 at step 2, got %d at step %d", eb, step)
	}
}

func TestStep3ConvergesTowardFairShare(t *testing.T) {
	m := New(900)
	m.Admit(&Container{Name: "a"}) // equal tier + weight
	m.Admit(&Container{Name: "b"})
	report(m, "a", 0, 600)
	report(m, "b", 0, 500) // device 1100 > 900, fair = 450 each
	plan := m.Plan()
	// Both above their share: each gives down to it, rather than all 200 from a,
	// which would leave a (400) below b (500) and make b the victim next period.
	if ea, _ := evictedFrom(plan, "a"); ea != 150 {
		t.Fatalf("a should give 150 (600 -> its 450 share), got %d (plan %+v)", ea, plan)
	}
	if eb, _ := evictedFrom(plan, "b"); eb != 50 {
		t.Fatalf("b should give 50 (500 -> its 450 share), got %d (plan %+v)", eb, plan)
	}
}

// TestNeverBelowShareWhileAnotherAbove is the victim-flip case: the old greedy
// rule took the whole shortfall from whoever was highest, pushing it below its
// neighbour, so the victim alternated every period.
func TestNeverBelowShareWhileAnotherAbove(t *testing.T) {
	m := New(1000)
	m.Admit(&Container{Name: "a"})
	m.Admit(&Container{Name: "b"})
	report(m, "a", 0, 520) // 20 above its 500 share
	report(m, "b", 0, 900) // 400 above; device 1420, need 420
	plan := m.Plan()
	eb, _ := evictedFrom(plan, "b")
	ea, _ := evictedFrom(plan, "a")
	if eb != 400 || ea != 20 {
		t.Fatalf("want b 400 (to its share) and a 20 (to its share), got b %d a %d (plan %+v)", eb, ea, plan)
	}
	// Applying it leaves both at their share, so the next period is stable.
	report(m, "a", 0, 520-ea)
	report(m, "b", 0, 900-eb)
	if plan := m.Plan(); len(plan) != 0 {
		t.Fatalf("at the fair split there should be nothing to do, got %+v", plan)
	}
}

func TestConvergenceBandIgnoresJitter(t *testing.T) {
	m := New(1000)
	m.SetConvergence(64, 0)
	m.Admit(&Container{Name: "a"})
	m.Admit(&Container{Name: "b"})
	report(m, "a", 0, 530) // 30 above its share: inside the band
	report(m, "b", 0, 900) // 400 above; need 430
	plan := m.Plan()
	eb, _ := evictedFrom(plan, "b")
	ea, _ := evictedFrom(plan, "a")
	if eb < 400 || ea >= 30 {
		t.Fatalf("b should give its 400 overshoot and a under its 30 jitter, got b %d a %d (plan %+v)", eb, ea, plan)
	}
	if left := m.DeviceResident() - totalEvicted(plan); left > 1000 {
		t.Fatalf("plan should bring device to <=1000, leaves %d", left)
	}
}

func TestWithinBandTakenProportionally(t *testing.T) {
	m := New(1000)
	m.SetConvergence(64, 0)
	m.Admit(&Container{Name: "a"})
	m.Admit(&Container{Name: "b"})
	report(m, "a", 0, 520) // both above their 500 share, but within the band,
	report(m, "b", 0, 530) // so (a) takes nothing; device 1050, need 50
	plan := m.Plan()
	ea, _ := evictedFrom(plan, "a")
	eb, _ := evictedFrom(plan, "b")
	if ea == 0 || eb == 0 {
		t.Fatalf("the shortfall should be shared, not taken from one: a %d b %d (plan %+v)", ea, eb, plan)
	}
	if ea > eb {
		t.Fatalf("a holds less above its floor than b, so it should give no more: a %d b %d", ea, eb)
	}
	if left := m.DeviceResident() - totalEvicted(plan); left > 1000 {
		t.Fatalf("plan should bring device to <=1000, leaves %d", left)
	}
}

func TestCapTrimTolerance(t *testing.T) {
	m := New(1000)
	m.SetConvergence(0, 64)
	m.Admit(&Container{Name: "a", ManagedCap: 300})
	report(m, "a", 0, 340) // 40 over: within tolerance
	if plan := m.Plan(); len(plan) != 0 {
		t.Fatalf("overshoot within tolerance should not be trimmed, got %+v", plan)
	}
	report(m, "a", 0, 400) // 100 over: trimmed back to the cap
	if b, step := evictedFrom(m.Plan(), "a"); b != 100 || step != 1 {
		t.Fatalf("want 100 at step 1, got %d at step %d", b, step)
	}
}

func TestSlack(t *testing.T) {
	m := New(1000)
	m.SetHeadroomPerContainer(100)
	m.Admit(&Container{Name: "a"})
	m.Admit(&Container{Name: "b"}) // threshold 800
	report(m, "a", 50, 300)
	report(m, "b", 50, 200) // device 600
	if got := m.Slack(); got != 200 {
		t.Fatalf("Slack = %d, want 200", got)
	}
	report(m, "b", 50, 500) // device 900 > 800
	if got := m.Slack(); got != 0 {
		t.Fatalf("Slack over threshold = %d, want 0", got)
	}
}

func TestStep4BelowFloorLast(t *testing.T) {
	// Floors summing above physical are only reachable by over-admission or
	// pinned growth; populate directly to exercise the step-4 path, as the
	// Python reference does. Admit normally prevents this.
	m := New(500)
	m.c["a"] = &Container{Name: "a", ManagedFloor: 400, ManagedResident: 400}
	m.c["b"] = &Container{Name: "b", ManagedFloor: 400, ManagedResident: 400}
	plan := m.Plan() // device 800 > 500
	if got := m.DeviceResident() - totalEvicted(plan); got > 500 {
		t.Fatalf("plan should bring device to <=500, leaves %d", got)
	}
	if !hasStep(plan, 4) {
		t.Fatalf("expected a step-4 (below floor) eviction, plan %+v", plan)
	}
}

func TestProtectedFloorSparesHotSet(t *testing.T) {
	m := New(500)
	m.Admit(&Container{Name: "a", ManagedFloor: 300})
	m.Admit(&Container{Name: "b", ManagedFloor: 0})
	report(m, "a", 0, 400) // 100 above its floor
	report(m, "b", 0, 300) // device 700 > 500
	plan := m.Plan()
	if ea, _ := evictedFrom(plan, "a"); ea != 0 {
		t.Fatalf("floor-protected a should be spared, evicted %d", ea)
	}
	if eb, _ := evictedFrom(plan, "b"); eb != 200 {
		t.Fatalf("b (floor 0) should give 200, got %d", eb)
	}
}

func TestPlanEmptyWhenUnderPhysical(t *testing.T) {
	m := New(1000)
	m.Admit(&Container{Name: "a"})
	m.Admit(&Container{Name: "b"})
	report(m, "a", 0, 400)
	report(m, "b", 0, 300) // device 700 <= 1000
	if plan := m.Plan(); len(plan) != 0 {
		t.Fatalf("no pressure, expected empty plan, got %+v", plan)
	}
}

func totalEvicted(plan []Evict) uint64 {
	var t uint64
	for _, e := range plan {
		t += e.Bytes
	}
	return t
}

func hasStep(plan []Evict, step int) bool {
	for _, e := range plan {
		if e.Step == step {
			return true
		}
	}
	return false
}
