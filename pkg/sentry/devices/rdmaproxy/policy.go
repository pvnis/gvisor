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

package rdmaproxy

import (
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sync"
)

// Policy is the control-path tenant-isolation engine for a sandbox's RDMA
// usage. It is the gVisor-side enforcement point described in
// docs/gvisor-rdma/ADR-0001: the verbs data path (post_send via a mapped
// doorbell) bypasses the sentry, but because a reliable-connected QP can only
// ever reach the peer and protection domain fixed at connection time, admission
// control over connection setup and resource creation is sufficient to keep one
// tenant out of another tenant's memory on a shared VF.
//
// A policy instance is per-sandbox (runsc is per-sandbox), shared across all of
// the sandbox's uverbs fds.
//
// +stateify savable
type Policy struct {
	// tenant is this sandbox's tenant identity, platform-asserted via the runsc
	// OCI annotation (not tenant-settable). When set together with registry, the
	// connection-setup admission check is active. Empty = no peer-tenant check.
	tenant string

	// registry resolves a remote QP's tenant at connection setup (the per-node
	// agent, ADR-0001 "Peer-tenant resolution"). nil = peer-tenant check
	// inactive (single-tenant / unconfigured passthrough).
	registry RegistryClient `state:"nosave"`

	// allowedGIDSubnets / tenantGIDIndex are the slice-2 GID primitives. On the
	// current flat VPC (one GID subnet, ~one GID per node) a GID identifies a
	// node, not a tenant, so these cannot separate tenants and are SUPERSEDED by
	// the peer-tenant check above (ADR-0001 decision 2026-12-09). They are kept
	// dormant (both unset by default) and become meaningful again only under a
	// future per-tenant GID/VLAN; they are not the enforcement path.
	allowedGIDSubnets [][]byte
	tenantGIDIndex    int

	// maxMRs caps the number of memory regions registered by this sandbox. 0
	// means unlimited. Bounds rkey-spray and registration DoS.
	maxMRs uint64

	// enforce selects enforcement vs. audit-only for the non-fatal rules. The
	// hard rejections always apply regardless: raw-packet QP, flow steering, and
	// the entire driver-specific (mlx5 DEVX) object namespace (see checkVerb).
	// Default-deny of unknown core (object, method) pairs is gated on enforce; it
	// is off by default in slice 1 so the proxy mechanics can be validated
	// against real rdma-core traffic before the allowlist is proven complete.
	enforce bool

	mu sync.Mutex `state:"nosave"`
	// +checklocks:mu
	mrCount uint64
}

// NewPolicy returns the default policy: hard rejections on, MR cap and GID
// pinning unset, default-deny off (audit mode).
func NewPolicy() *Policy {
	return &Policy{
		enforce:        false,
		tenantGIDIndex: -1,
	}
}

// SetRegistry activates connection-setup tenant isolation: tenant is this
// sandbox's platform-asserted identity and client resolves remote QPs' tenants
// at RTR. Both must be non-empty/non-nil to enable the check. Called from the
// boot wiring (ADR-0001 Action Item 2).
func (p *Policy) SetRegistry(tenant string, client RegistryClient) {
	p.tenant = tenant
	p.registry = client
}

// peerCheckEnabled reports whether the connection-setup same-tenant check is
// active. When false (single-tenant / unconfigured), checkModifyQP is a
// passthrough and modify_qp forwarding is never broken by this policy.
func (p *Policy) peerCheckEnabled() bool {
	return p.registry != nil && p.tenant != ""
}

// SetTenantGID configures the SUPERSEDED GID primitives (see the struct
// comment). Retained for a future per-tenant GID/VLAN; not the enforcement path
// on the current flat VPC.
func (p *Policy) SetTenantGID(gidIndex int, subnets [][]byte) {
	p.tenantGIDIndex = gidIndex
	p.allowedGIDSubnets = subnets
}

func (p *Policy) gidEnforcementEnabled() bool {
	return p.tenantGIDIndex >= 0 || len(p.allowedGIDSubnets) > 0
}

// RegisterQP records that a newly-created QP belongs to this sandbox's tenant,
// so remote peers can resolve it at connection setup. Best-effort: on failure
// it logs and returns nil — the QP is usable locally but, being unregistered,
// peers resolving it will fail closed (no security hole, loud availability
// degradation). No-op when the peer check is inactive.
func (p *Policy) RegisterQP(qpn uint32) {
	if !p.peerCheckEnabled() {
		return
	}
	if err := p.registry.Register(qpn, p.tenant); err != nil {
		log.Warningf("rdmaproxy: failed to register QP %d for tenant %q: %v (peers will fail closed to it)", qpn, p.tenant, err)
	}
}

// DeregisterQP removes a destroyed QP's mapping (best-effort cleanup; the agent
// also drops a sandbox's QPs on teardown). No-op when the peer check is inactive.
func (p *Policy) DeregisterQP(qpn uint32) {
	if !p.peerCheckEnabled() {
		return
	}
	if err := p.registry.Deregister(qpn); err != nil {
		log.Warningf("rdmaproxy: failed to deregister QP %d: %v", qpn, err)
	}
}

// checkPeerTenant admits a connection only to a remote QP of the same tenant.
// Fail-closed: any resolution error or unknown peer is a refusal (EPERM).
func (p *Policy) checkPeerTenant(dgid []byte, peerQPN uint32) error {
	peerTenant, found, err := p.registry.QueryPeerTenant(dgid, peerQPN)
	if err != nil {
		log.Warningf("rdmaproxy: refusing modify_qp→RTR: peer-tenant lookup failed (gid=%x qpn=%d): %v", dgid, peerQPN, err)
		return linuxerr.EPERM
	}
	if !found {
		log.Warningf("rdmaproxy: refusing modify_qp→RTR to unknown peer (gid=%x qpn=%d)", dgid, peerQPN)
		return linuxerr.EPERM
	}
	if peerTenant != p.tenant {
		log.Warningf("rdmaproxy: refusing cross-tenant modify_qp→RTR: own=%q peer=%q (gid=%x qpn=%d)", p.tenant, peerTenant, dgid, peerQPN)
		return linuxerr.EPERM
	}
	return nil
}

// checkVerb applies the isolation policy to one RDMA_VERBS_IOCTL. It returns a
// non-nil error (EPERM) to refuse the command.
func (p *Policy) checkVerb(t *kernel.Task, hdr *linux.IBUverbsIoctlHdr, attrs []linux.IBUverbsAttr) error {
	// Fail-closed on the entire driver-specific object namespace (mlx5 DEVX and
	// its relatives: DEVX_OBJ/UMEM, FLOW_MATCHER, UAR, VAR, ...), always — this
	// is NOT gated on enforce/audit mode. The ADR-0001 isolation argument reasons
	// only about the core verbs interface (QP/CQ/MR creation + the modify_qp→RTR
	// peer-tenant check); DEVX lets userspace create QPs, flow steering and UARs
	// directly in firmware, entirely outside that model, so a tenant on the
	// shared VF could use it to stand up a QP that never hits checkModifyQP and
	// thereby escape the peer-tenant check. Until DEVX is brought under the
	// isolation model (ADR-0002 slices A–D), refuse the whole driver namespace.
	// Namespace 0 is core verbs; any non-zero namespace is driver-specific.
	if hdr.ObjectID&linux.UVERBS_ID_NS_MASK != 0 {
		log.Warningf("rdmaproxy: refusing driver-specific uverbs object %#x (mlx5 DEVX / direct-firmware interface) — not supported under RDMA tenant isolation (ADR-0002)", hdr.ObjectID)
		return linuxerr.EPERM
	}

	switch hdr.ObjectID {
	case linux.UVERBS_OBJECT_QP:
		if hdr.MethodID == linux.UVERBS_METHOD_QP_CREATE {
			if err := p.checkQPCreate(attrs); err != nil {
				return err
			}
		}
	case linux.UVERBS_OBJECT_FLOW:
		// User-defined flow steering is used to divert raw traffic and is not
		// needed for within-tenant RC/UD RoCE. Refuse it: a tenant able to
		// install flow rules on the shared VF could steer another tenant's
		// traffic. Always enforced.
		log.Warningf("rdmaproxy: refusing flow-steering verb (object=FLOW) for tenant isolation")
		return linuxerr.EPERM
	case linux.UVERBS_OBJECT_MR:
		if err := p.checkMRCreate(hdr); err != nil {
			return err
		}
	}

	// Default-deny of unknown object/method pairs. Off by default in slice 1.
	// When enabled, only an explicit allowlist of (object, method) is permitted.
	if p.enforce && !p.verbAllowed(hdr.ObjectID, hdr.MethodID) {
		log.Warningf("rdmaproxy: default-deny: object=%d method=%d not in allowlist", hdr.ObjectID, hdr.MethodID)
		return linuxerr.EPERM
	}
	return nil
}

// checkQPCreate rejects raw-packet (and, implicitly via future allowlist,
// other unsafe) QP types. A raw-packet QP lets userspace send and receive
// arbitrary link-layer frames on the shared VF, which would let a tenant forge
// or snoop another tenant's RoCE traffic — bypassing the connection model that
// the isolation argument relies on.
func (p *Policy) checkQPCreate(attrs []linux.IBUverbsAttr) error {
	for i := range attrs {
		a := &attrs[i]
		if a.AttrID != linux.UVERBS_ATTR_CREATE_QP_TYPE {
			continue
		}
		// The QP type is a small enum stored inline in Data.
		if a.Data == linux.IB_UVERBS_QPT_RAW_PACKET {
			log.Warningf("rdmaproxy: refusing RAW_PACKET QP creation for tenant isolation")
			return linuxerr.EPERM
		}
	}
	return nil
}

// checkMRCreate enforces the per-sandbox memory-region cap. We count MR-object
// methods other than destroy as registrations.
//
// TODO(rdmaproxy): decrement on MR destroy and distinguish create vs. rereg; a
// pure count of create methods over-counts if MRs are destroyed and re-created.
func (p *Policy) checkMRCreate(hdr *linux.IBUverbsIoctlHdr) error {
	if p.maxMRs == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.mrCount >= p.maxMRs {
		log.Warningf("rdmaproxy: refusing MR registration, cap %d reached", p.maxMRs)
		return linuxerr.EPERM
	}
	p.mrCount++
	return nil
}

// checkModifyQP is the control-path admission point for connection
// establishment (ADR-0001). It operates on the body of a legacy MODIFY_QP
// write() command (the bytes after the command header); body may be mutated in
// place by the (dormant) GID pinning.
//
// The RTR transition (IB_QP_AV set) burns the peer identity into the QP's
// hardware context: the remote GID (dgid → remote node) and the remote QP
// number (dest_qp_num). The primary control resolves that peer's tenant via the
// node agent and refuses the transition unless it matches this sandbox's tenant
// — so an RC/UC QP (and hence its sentry-bypassing data path) can only ever be
// connected within its tenant. Enforced identically on the initiator and the
// acceptor, so neither a cross-tenant connect nor a cross-tenant accept forms.
//
// When neither the peer check nor the (superseded) GID primitives are
// configured, it is a pure passthrough, so it never breaks modify_qp forwarding.
func (p *Policy) checkModifyQP(body []byte) error {
	if !p.peerCheckEnabled() && !p.gidEnforcementEnabled() {
		return nil
	}
	if len(body) < linux.SizeofIBUverbsModifyQP {
		log.Warningf("rdmaproxy: modify_qp body too short (%d < %d)", len(body), linux.SizeofIBUverbsModifyQP)
		return linuxerr.EINVAL
	}
	var m linux.IBUverbsModifyQP
	m.UnmarshalBytes(body)
	// Only the RTR transition of a connected (RC/UC) QP sets the address vector
	// and remote QPN; nothing to admit otherwise.
	if m.AttrMask&linux.IB_QP_AV_MASK == 0 {
		return nil
	}

	// Primary control: same-tenant admission at connection setup.
	if p.peerCheckEnabled() {
		if err := p.checkPeerTenant(m.Dest.Dgid[:], m.DestQpNum); err != nil {
			return err
		}
	}

	// Superseded GID primitives — dormant unless a per-tenant GID is configured.
	if p.gidEnforcementEnabled() {
		if len(p.allowedGIDSubnets) > 0 && !gidInSubnets(m.Dest.Dgid[:], p.allowedGIDSubnets) {
			log.Warningf("rdmaproxy: refusing modify_qp to out-of-tenant remote GID %x", m.Dest.Dgid)
			return linuxerr.EPERM
		}
		if p.tenantGIDIndex >= 0 && int(m.Dest.SgidIndex) != p.tenantGIDIndex {
			m.Dest.SgidIndex = uint8(p.tenantGIDIndex)
			m.MarshalBytes(body)
		}
	}
	return nil
}

// gidInSubnets reports whether gid has any of the given byte prefixes.
func gidInSubnets(gid []byte, subnets [][]byte) bool {
	for _, s := range subnets {
		if len(s) <= len(gid) && string(gid[:len(s)]) == string(s) {
			return true
		}
	}
	return false
}

// verbAllowed is the default-deny allowlist of (object, method) pairs. It is
// consulted only when enforce is set. The allowlist is intentionally
// conservative; expand it as verbs are validated against real traffic.
func (p *Policy) verbAllowed(objectID, methodID uint16) bool {
	switch objectID {
	case linux.UVERBS_OBJECT_DEVICE,
		linux.UVERBS_OBJECT_PD,
		linux.UVERBS_OBJECT_CQ,
		linux.UVERBS_OBJECT_QP,
		linux.UVERBS_OBJECT_MR,
		linux.UVERBS_OBJECT_AH,
		linux.UVERBS_OBJECT_SRQ,
		linux.UVERBS_OBJECT_COMP_CHANNEL,
		linux.UVERBS_OBJECT_ASYNC_EVENT:
		return true
	default:
		return false
	}
}
