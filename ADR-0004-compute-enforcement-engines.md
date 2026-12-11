# ADR-0004: Two GPU compute-enforcement engines — keep the in-Sentry computeGate; converge gpucpd onto it

**Status:** Accepted
**Date:** 2026-12-11
**Deciders:** GPU infra lead (Dan)

> _Mirrored in this repo because the decision governs gVisor's `pkg/gpusched` +
> `nvproxy/computegate.go` (and `amdproxy`). Canonical copy and revisit tracker live
> in the control-plane repo: `gpucpd` `docs/ADR-0004-compute-enforcement-engines.md`
> and issue `pvnis/gpucpd#1`. Paths like `src/compute.rs` / `P2a-*.md` below are
> gpucpd-relative._

## Context

The multi-tenant gVisor GPU stack has, as of today, **two independent engines that
can divide a GPU's compute between sandboxes**. They look interchangeable from the
outside (both are "the weighted GPU scheduler") but enforce through completely
different mechanisms, and a day was lost to a debugging paradox ("the software is
the same — how did it work on fury but read 1:1 on midori?") before the split was
understood. This ADR records the architecture and the decision not to collapse it
hastily.

### Engine 1 — in-Sentry computeGate (`pkg/gpusched` + `nvproxy/computegate.go`)

- Driven by the `runsc gpu-scheduler` subcommand behind `--nvproxy-gpu-scheduler-socket`.
- Enforcement lives **inside each sandbox's Sentry**: the `computeGate` revokes the
  sandbox's own GPU ring-buffer mapping for part of each 100 ms period, so the next
  submission faults and is held until the sandbox is permitted to run. The scheduler
  hands each gate a per-period **`gpusched.Grant`** (window); the share is set by
  **`--nvproxy-gpu-weight`**. Work-conserving: an idle tenant's time is reassigned.
- **Keys on nothing host-side — no Sentry pid is involved.**
- A static fallback, **`--nvproxy-gpu-compute-percent`**, is a fixed self-cap with no
  daemon at all (the "naive" scheduler in the adversarial comparison).
- This engine carries all the published/validated results: `website/blog/2026-08-07-gpu-slicing.md`
  (300:100 → 3.00:1; long-kernel *packing* abuse 2.08:1 without measurement → 1.37:1
  with), `GPU-ISOLATION.md`, `NVIDIA-COMPUTE-ISOLATION.md`, `SECURITY-FINDINGS.md`.
- **Shared with AMD:** `pkg/sentry/devices/amdproxy/timeslice.go` imports `pkg/gpusched`
  and runs on `gpusched.Grant` / `setGrant`. AMD slicing (`tenant-amdshare`) depends on it.
- Portable: works on the stock NVIDIA driver (submission-gating needs no forked module).

### Engine 2 — host gpucpd daemon (ADR-0001, Rust)

- Enforces by writing `detach <pid>` / `attach <pid>` to **`/proc/driver/nvidia/gpusched`**
  (the `ProcGpusched` enactor), keyed by the **Sentry host pid** carried in the
  registration Hello. A separate reimplementation of the scheduling policy as a
  host-side control plane, originally introduced as a *shadow* of the scheduler socket
  (`P2a-nvproxy-shadow-registration.md`).
- Depends on the **forked** nvidia modules (`nvidia-uvm-gmemctl`, `/proc/driver/nvidia/gpusched`).
- Memory control (gmem) is keyed by `group_id` and is unaffected by any of the below;
  only *compute* enforcement keys on the pid.

### How the paradox arose

midori `nv-0`/`nv-1` **cut over** to gpucpd: `/etc/runsc/config.toml` has
`nvproxy-gpu-scheduler-socket` commented out (`# CUTOVER(gpucpd):`) and points at
`nvproxy-gpucpd-socket`. So Engine 1 is **off** for NVIDIA on midori and Engine 2 is
the sole enforcer. The deployed runsc announced `pid=0` (the announce had no pid arg
on that branch), so every weighted tenant was dropped from gpucpd's credit planner and
compute weights were inert (a clean 1:1). See `gpucpd-compute-weight-benchmark` /
the fix in gvisor `fix/gpucpd-announce-sentry-pid` (merged to `gpuslicing`, commit
9090a2103; deployed on nv-0 + nv-1 as runsc `9090a21033c8`, 2026-12-11).

**fury** (gvisor-fury, T400) ran **Engine 1**, which needs no pid — which is why
weighting "worked" there on the same codebase. The comment in `src/compute.rs`
(`credit_duty_cycle_divides_three_to_one`) — "the number fury couldn't measure on
hardware because the Sentry gate also divides" — is the same split: on fury both
engines were live and the runlist-only ratio could not be isolated.

### Critical capability gap

`NVIDIA-COMPUTE-ISOLATION.md` **CORRECTION 2** establishes that the `/proc` runlist
detach (Engine 2) **cannot preempt a running kernel** on the current GSP: mid-run
detach of a saturating tenant has no effect, and `CHANNEL_PREEMPTIVE_REMOVAL` returns
`NV_ERR_NOT_SUPPORTED`. The runlist only bites when a channel *idles*. The adversarial
containment (long-kernel / packing abuse) comes from Engine 1's submission-gating +
measurement, **not** from Engine 2. So the engine midori promoted to primary is the
*weaker* one for adversarial isolation, and the validated 3:1 bench on midori
(2026-12-11) measured only ~1.4:1 on bursty vLLM partly for this reason.

## Decision

**Keep Engine 1 (the in-Sentry computeGate / `pkg/gpusched`). Do not remove it.**

It is disabled only in midori's NVIDIA *config*, not superseded in the code. Removing
it would (a) break AMD slicing, which shares `pkg/gpusched`; (b) delete the only engine
with adversarial-preemption robustness on NVIDIA; (c) remove the standalone
`--nvproxy-gpu-compute-percent` cap; and (d) trade a stock-driver-portable mechanism
for sole reliance on the forked-module `/proc` path. On midori it costs nothing at
runtime while disabled.

The intended long-term convergence is the **opposite** of removal: make gpucpd the host
coordinator that **supplies Grants to the in-Sentry computeGate** (the `scheduled`
mode that already exists and that AMD already uses), rather than enforcing via the
pid-keyed `/proc` runlist. This is tracked for a later, deliberate change — see Action
Items.

## Options Considered

### Option A: Remove the Sentry-side divider (NVIDIA), keep `pkg/gpusched` for AMD only
| Dimension | Assessment |
|-----------|------------|
| Complexity | High (disentangle NVIDIA from shared `pkg/gpusched`) |
| Risk | High — one-way door; regresses NVIDIA adversarial isolation |
| Benefit | Less code on the NVIDIA path only |

**Pros:** single NVIDIA enforcement engine; less surface.
**Cons:** loses preemptive/adversarial containment on NVIDIA (CORRECTION 2); loses
`--nvproxy-gpu-compute-percent`; risks AMD coupling; abandons stock-driver portability;
hard to reverse (the hardening + published results live here). **Rejected.**

### Option B: Keep both; Engine 1 config-disabled on midori NVIDIA (status quo)
| Dimension | Assessment |
|-----------|------------|
| Complexity | None |
| Risk | Low |
| Benefit | Retains AMD, the static cap, and the adversarial engine at zero runtime cost |

**Pros:** no work; nothing lost; convergence stays open.
**Cons:** two engines coexist; the pid-keyed path remains primary on midori with its
preemption gap. **Accepted as the current state.**

### Option C: Converge — gpucpd drives the computeGate via Grants (target)
| Dimension | Assessment |
|-----------|------------|
| Complexity | Medium (gpucpd emits `Assignment{Grant}`; wire + enactor) |
| Risk | Medium (new wire path; needs revalidation) |
| Benefit | One primitive for NV+AMD; preemption + work-conservation; **no pid dependency** |

**Pros:** keeps gpucpd's cross-node/tenant-set control-plane value while enforcing
through the proven in-Sentry gate; the pid bug fixed in `fix/gpucpd-announce-sentry-pid`
would be moot (grants ride the socket). **Deferred — tracked by the revisit issue.**

## Consequences

- **Easier:** AMD slicing, the static `--nvproxy-gpu-compute-percent` cap, and the
  adversarial-isolation story all remain intact and supported.
- **Harder / to revisit:** two engines coexist; midori's primary (gpucpd `/proc`
  runlist) cannot preempt a running kernel, so adversarial compute isolation on midori
  NVIDIA is weaker than the engine's proven ceiling until Option C lands.
- **Watch:** anyone editing `pkg/gpusched` must treat it as shared NV+AMD code.

## Action Items

1. [ ] Track the Option-C convergence (gpucpd supplies Grants to the computeGate;
       retire the pid-keyed `/proc` runlist as the midori NVIDIA primary) —
       **pvnis/gpucpd#1** (this ADR's revisit ticket).
2. [ ] Before any future "simplify the scheduler" work, re-read this ADR: the two
       engines are not redundant.
3. [ ] When Option C is scheduled, revalidate the adversarial (packing) results on
       midori hardware under the gpucpd-driven gate.
