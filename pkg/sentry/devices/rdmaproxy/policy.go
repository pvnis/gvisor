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

// policy is the control-path tenant-isolation engine for a sandbox's RDMA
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
	// allowedGIDSubnets, when non-empty, restricts the remote GIDs a QP may be
	// connected to (RTR, modify_qp with IB_QP_AV) to GIDs having one of these
	// byte prefixes. GID/VLAN is the per-tenant label (ADR-0001): a tenant's QP
	// may only reach remote endpoints in its own tenant's subnet. Empty = no
	// remote-GID restriction (enforcement inactive).
	//
	// TODO(rdmaproxy): plumb the tenant's GID subnet(s) from the pod spec /
	// device assignment (ADR-0001 Action Item 2). Until then this is empty and
	// the rule is a no-op passthrough; the logic and hook are live and tested.
	allowedGIDSubnets [][]byte

	// tenantGIDIndex, when >= 0, is the source GID index the sandbox is pinned
	// to: on modify_qp with IB_QP_AV the sgid_index is overwritten with this
	// value, so a tenant cannot source traffic from another tenant's GID. -1 =
	// unset (no pinning).
	tenantGIDIndex int

	// maxMRs caps the number of memory regions registered by this sandbox. 0
	// means unlimited. Bounds rkey-spray and registration DoS.
	maxMRs uint64

	// enforce selects enforcement vs. audit-only for the non-fatal rules. The
	// hard rejections (raw-packet QP, flow steering) always apply. Default-deny
	// of unknown (object, method) pairs is gated on enforce; it is off by
	// default in slice 1 so the proxy mechanics can be validated against real
	// rdma-core traffic before the allowlist is proven complete.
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

// SetTenantGID configures per-tenant GID isolation: the source GID index the
// sandbox is pinned to (gidIndex, or -1 to leave unpinned) and the set of
// remote-GID byte prefixes the sandbox may connect to (subnets, or nil for no
// restriction). Intended to be called from the boot wiring once the tenant's
// GID/VLAN assignment is plumbed (ADR-0001 Action Item 2).
func (p *Policy) SetTenantGID(gidIndex int, subnets [][]byte) {
	p.tenantGIDIndex = gidIndex
	p.allowedGIDSubnets = subnets
}

// gidEnforcementEnabled reports whether any GID isolation is configured. When
// false, checkModifyQP is a pure passthrough (it does not even parse the
// command), so forwarding modify_qp is never broken by this policy.
func (p *Policy) gidEnforcementEnabled() bool {
	return p.tenantGIDIndex >= 0 || len(p.allowedGIDSubnets) > 0
}

// checkVerb applies the isolation policy to one RDMA_VERBS_IOCTL. It returns a
// non-nil error (EPERM) to refuse the command.
func (p *Policy) checkVerb(t *kernel.Task, hdr *linux.IBUverbsIoctlHdr, attrs []linux.IBUverbsAttr) error {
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

// checkModifyQP enforces the tenant-isolation rules on the body of a legacy
// MODIFY_QP write() command (the bytes after the command header). body may be
// mutated in place to pin the source GID index.
//
// This is the control-path admission point for connection establishment
// (ADR-0001): the RTR transition carries the address vector with the remote GID
// (dgid) and the source GID index (sgid_index). We refuse a remote GID outside
// the tenant's subnet, and pin the source GID index to the tenant's, so a QP
// can only ever be connected within its tenant. Because a reliable-connected
// QP's data path can only reach the peer and PD fixed here, this is sufficient
// to confine the (sentry-bypassing) data path to the tenant.
//
// When no GID isolation is configured it is a pure passthrough (returns nil
// without parsing), so it never breaks modify_qp forwarding.
func (p *Policy) checkModifyQP(body []byte) error {
	if !p.gidEnforcementEnabled() {
		return nil
	}
	if len(body) < linux.SizeofIBUverbsModifyQP {
		log.Warningf("rdmaproxy: modify_qp body too short (%d < %d)", len(body), linux.SizeofIBUverbsModifyQP)
		return linuxerr.EINVAL
	}
	var m linux.IBUverbsModifyQP
	m.UnmarshalBytes(body)
	// Only the transition that sets the address vector carries a GID.
	if m.AttrMask&linux.IB_QP_AV_MASK == 0 {
		return nil
	}
	if len(p.allowedGIDSubnets) > 0 && !gidInSubnets(m.Dest.Dgid[:], p.allowedGIDSubnets) {
		log.Warningf("rdmaproxy: refusing modify_qp to out-of-tenant remote GID %x", m.Dest.Dgid)
		return linuxerr.EPERM
	}
	if p.tenantGIDIndex >= 0 && int(m.Dest.SgidIndex) != p.tenantGIDIndex {
		// Pin the source GID index to the tenant's, in place.
		m.Dest.SgidIndex = uint8(p.tenantGIDIndex)
		m.MarshalBytes(body)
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
