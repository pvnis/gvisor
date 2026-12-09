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
	"testing"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
)

// modifyQPBody builds the body (bytes after the command header) of a MODIFY_QP
// write() command with the given attr mask, remote GID and source GID index.
func modifyQPBody(attrMask uint32, dgid [16]uint8, sgidIndex uint8) []byte {
	m := linux.IBUverbsModifyQP{AttrMask: attrMask}
	m.Dest.Dgid = dgid
	m.Dest.SgidIndex = sgidIndex
	buf := make([]byte, linux.SizeofIBUverbsModifyQP)
	m.MarshalBytes(buf)
	return buf
}

func sgidIndexOf(t *testing.T, body []byte) uint8 {
	t.Helper()
	var m linux.IBUverbsModifyQP
	m.UnmarshalBytes(body)
	return m.Dest.SgidIndex
}

func TestCheckModifyQP(t *testing.T) {
	allowed := [16]uint8{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	rejected := [16]uint8{9, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	subnet := [][]byte{{0, 1, 2, 3}}

	t.Run("unconfigured is passthrough", func(t *testing.T) {
		p := NewPolicy()
		body := modifyQPBody(linux.IB_QP_AV_MASK, rejected, 7)
		if err := p.checkModifyQP(body); err != nil {
			t.Fatalf("unconfigured policy rejected modify_qp: %v", err)
		}
		if got := sgidIndexOf(t, body); got != 7 {
			t.Errorf("unconfigured policy mutated sgid_index: got %d, want 7", got)
		}
	})

	t.Run("av unset is ignored", func(t *testing.T) {
		p := &Policy{tenantGIDIndex: 3, allowedGIDSubnets: subnet}
		body := modifyQPBody(0 /* no IB_QP_AV */, rejected, 7)
		if err := p.checkModifyQP(body); err != nil {
			t.Fatalf("policy rejected a non-AV transition: %v", err)
		}
		if got := sgidIndexOf(t, body); got != 7 {
			t.Errorf("non-AV transition mutated sgid_index: got %d, want 7", got)
		}
	})

	t.Run("allowed remote GID is pinned", func(t *testing.T) {
		p := &Policy{tenantGIDIndex: 3, allowedGIDSubnets: subnet}
		body := modifyQPBody(linux.IB_QP_AV_MASK, allowed, 7)
		if err := p.checkModifyQP(body); err != nil {
			t.Fatalf("policy rejected an in-subnet remote GID: %v", err)
		}
		if got := sgidIndexOf(t, body); got != 3 {
			t.Errorf("sgid_index not pinned: got %d, want 3", got)
		}
	})

	t.Run("out-of-tenant remote GID is refused", func(t *testing.T) {
		p := &Policy{tenantGIDIndex: 3, allowedGIDSubnets: subnet}
		body := modifyQPBody(linux.IB_QP_AV_MASK, rejected, 7)
		if err := p.checkModifyQP(body); !linuxerr.Equals(linuxerr.EPERM, err) {
			t.Fatalf("expected EPERM for out-of-tenant GID, got %v", err)
		}
	})

	t.Run("pin only, no subnet restriction", func(t *testing.T) {
		p := &Policy{tenantGIDIndex: 5}
		body := modifyQPBody(linux.IB_QP_AV_MASK, rejected, 7)
		if err := p.checkModifyQP(body); err != nil {
			t.Fatalf("pin-only policy rejected modify_qp: %v", err)
		}
		if got := sgidIndexOf(t, body); got != 5 {
			t.Errorf("sgid_index not pinned: got %d, want 5", got)
		}
	})
}

// fakeRegistry is an in-process RegistryClient for exercising the peer-tenant
// admission logic without a node agent.
type fakeRegistry struct {
	tenants map[uint32]string
	err     error
}

func (f *fakeRegistry) Register(qpn uint32, tenant string) error {
	if f.err != nil {
		return f.err
	}
	if f.tenants == nil {
		f.tenants = map[uint32]string{}
	}
	f.tenants[qpn] = tenant
	return nil
}

func (f *fakeRegistry) Deregister(qpn uint32) error {
	if f.err != nil {
		return f.err
	}
	delete(f.tenants, qpn)
	return nil
}

func (f *fakeRegistry) QueryPeerTenant(dgid []byte, qpn uint32) (string, bool, error) {
	if f.err != nil {
		return "", false, f.err
	}
	tnt, ok := f.tenants[qpn]
	return tnt, ok, nil
}

// modifyQPBodyPeer builds a MODIFY_QP body for the peer-tenant path: the RTR
// transition carrying the remote GID and remote QP number.
func modifyQPBodyPeer(attrMask uint32, dgid [16]uint8, destQPN uint32) []byte {
	m := linux.IBUverbsModifyQP{AttrMask: attrMask, DestQpNum: destQPN}
	m.Dest.Dgid = dgid
	buf := make([]byte, linux.SizeofIBUverbsModifyQP)
	m.MarshalBytes(buf)
	return buf
}

func TestCheckModifyQPPeerTenant(t *testing.T) {
	dgid := [16]uint8{0xfe, 0x80, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	const peerQPN = 42
	newPolicy := func(reg RegistryClient) *Policy {
		p := NewPolicy()
		p.SetRegistry("tenant-a", reg)
		return p
	}

	t.Run("same-tenant peer allowed", func(t *testing.T) {
		p := newPolicy(&fakeRegistry{tenants: map[uint32]string{peerQPN: "tenant-a"}})
		body := modifyQPBodyPeer(linux.IB_QP_AV_MASK, dgid, peerQPN)
		if err := p.checkModifyQP(body); err != nil {
			t.Fatalf("same-tenant RTR refused: %v", err)
		}
	})

	t.Run("cross-tenant peer refused", func(t *testing.T) {
		p := newPolicy(&fakeRegistry{tenants: map[uint32]string{peerQPN: "tenant-b"}})
		body := modifyQPBodyPeer(linux.IB_QP_AV_MASK, dgid, peerQPN)
		if err := p.checkModifyQP(body); !linuxerr.Equals(linuxerr.EPERM, err) {
			t.Fatalf("expected EPERM for cross-tenant peer, got %v", err)
		}
	})

	t.Run("unknown peer refused (fail-closed)", func(t *testing.T) {
		p := newPolicy(&fakeRegistry{tenants: map[uint32]string{}})
		body := modifyQPBodyPeer(linux.IB_QP_AV_MASK, dgid, peerQPN)
		if err := p.checkModifyQP(body); !linuxerr.Equals(linuxerr.EPERM, err) {
			t.Fatalf("expected EPERM for unknown peer, got %v", err)
		}
	})

	t.Run("registry error fails closed", func(t *testing.T) {
		p := newPolicy(&fakeRegistry{err: linuxerr.EIO})
		body := modifyQPBodyPeer(linux.IB_QP_AV_MASK, dgid, peerQPN)
		if err := p.checkModifyQP(body); !linuxerr.Equals(linuxerr.EPERM, err) {
			t.Fatalf("expected EPERM on registry error, got %v", err)
		}
	})

	t.Run("non-AV transition skips the query", func(t *testing.T) {
		// A registry that errors on any query; a non-AV modify must not touch it.
		p := newPolicy(&fakeRegistry{err: linuxerr.EIO})
		body := modifyQPBodyPeer(0 /* no IB_QP_AV */, dgid, peerQPN)
		if err := p.checkModifyQP(body); err != nil {
			t.Fatalf("non-AV transition hit the registry: %v", err)
		}
	})

	t.Run("register and deregister", func(t *testing.T) {
		reg := &fakeRegistry{}
		p := newPolicy(reg)
		p.RegisterQP(7)
		if reg.tenants[7] != "tenant-a" {
			t.Fatalf("RegisterQP did not record tenant: %v", reg.tenants)
		}
		p.DeregisterQP(7)
		if _, ok := reg.tenants[7]; ok {
			t.Errorf("DeregisterQP left a stale mapping: %v", reg.tenants)
		}
	})
}

// invokeWriteAttrs builds the inline attribute array of an INVOKE_WRITE ioctl
// carrying the given legacy write command number.
func invokeWriteAttrs(writeCmd uint64) []linux.IBUverbsAttr {
	return []linux.IBUverbsAttr{{
		AttrID: linux.UVERBS_ATTR_WRITE_CMD,
		Data:   writeCmd,
	}}
}

// TestAdmitInvokeWriteModifyQP proves the admission actually fires on the real
// traffic path: rdma-core tunnels modify_qp through INVOKE_WRITE (not raw
// write()), so the verbsIoctl dispatch must apply the same-tenant check to that
// ioctl. This exercises admitInvokeWrite — the exact call verbsIoctl makes —
// with the modify_qp body carried in the CORE_IN pointer attribute.
func TestAdmitInvokeWriteModifyQP(t *testing.T) {
	dgid := [16]uint8{0xfe, 0x80, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
	const peerQPN = 42
	newPolicy := func(reg RegistryClient) *Policy {
		p := NewPolicy()
		p.SetRegistry("tenant-a", reg)
		return p
	}
	coreIn := func(body []byte) []ptrAttr {
		return []ptrAttr{{attrID: linux.UVERBS_ATTR_CORE_IN, buf: body}}
	}

	t.Run("same-tenant RTR admitted via INVOKE_WRITE", func(t *testing.T) {
		p := newPolicy(&fakeRegistry{tenants: map[uint32]string{peerQPN: "tenant-a"}})
		attrs := invokeWriteAttrs(linux.IB_USER_VERBS_CMD_MODIFY_QP)
		body := modifyQPBodyPeer(linux.IB_QP_AV_MASK, dgid, peerQPN)
		if err := p.admitInvokeWrite(attrs, coreIn(body)); err != nil {
			t.Fatalf("same-tenant modify_qp via INVOKE_WRITE refused: %v", err)
		}
	})

	t.Run("cross-tenant RTR refused via INVOKE_WRITE", func(t *testing.T) {
		p := newPolicy(&fakeRegistry{tenants: map[uint32]string{peerQPN: "tenant-b"}})
		attrs := invokeWriteAttrs(linux.IB_USER_VERBS_CMD_MODIFY_QP)
		body := modifyQPBodyPeer(linux.IB_QP_AV_MASK, dgid, peerQPN)
		if err := p.admitInvokeWrite(attrs, coreIn(body)); !linuxerr.Equals(linuxerr.EPERM, err) {
			t.Fatalf("expected EPERM for cross-tenant modify_qp via INVOKE_WRITE, got %v", err)
		}
	})

	t.Run("unknown peer refused via INVOKE_WRITE (fail-closed)", func(t *testing.T) {
		p := newPolicy(&fakeRegistry{tenants: map[uint32]string{}})
		attrs := invokeWriteAttrs(linux.IB_USER_VERBS_CMD_MODIFY_QP)
		body := modifyQPBodyPeer(linux.IB_QP_AV_MASK, dgid, peerQPN)
		if err := p.admitInvokeWrite(attrs, coreIn(body)); !linuxerr.Equals(linuxerr.EPERM, err) {
			t.Fatalf("expected EPERM for unknown peer via INVOKE_WRITE, got %v", err)
		}
	})

	t.Run("non-modify_qp INVOKE_WRITE is passthrough", func(t *testing.T) {
		// A registry that errors on any query; a non-modify_qp tunneled command
		// (e.g. reg_mr) must not trigger the peer-tenant lookup.
		p := newPolicy(&fakeRegistry{err: linuxerr.EIO})
		attrs := invokeWriteAttrs(linux.IB_USER_VERBS_CMD_REG_MR)
		body := modifyQPBodyPeer(linux.IB_QP_AV_MASK, dgid, peerQPN)
		if err := p.admitInvokeWrite(attrs, coreIn(body)); err != nil {
			t.Fatalf("non-modify_qp INVOKE_WRITE hit the admission check: %v", err)
		}
	})
}

// TestCheckVerbRefusesDriverNamespace verifies ADR-0002 Action Item 0: the
// mlx5 DEVX / driver-specific object namespace is refused unconditionally,
// regardless of enforce vs. audit mode, because it bypasses the core-verbs
// isolation model (it can create QPs that never reach checkModifyQP).
func TestCheckVerbRefusesDriverNamespace(t *testing.T) {
	driverObjs := []uint16{
		linux.MLX5_IB_OBJECT_DEVX,
		linux.MLX5_IB_OBJECT_DEVX_OBJ,
		linux.MLX5_IB_OBJECT_DEVX_UMEM,
		linux.MLX5_IB_OBJECT_FLOW_MATCHER,
		linux.MLX5_IB_OBJECT_UAR,
	}
	for _, enforce := range []bool{false, true} {
		for _, obj := range driverObjs {
			p := NewPolicy()
			p.enforce = enforce
			hdr := &linux.IBUverbsIoctlHdr{ObjectID: obj}
			if err := p.checkVerb(nil, hdr, nil); !linuxerr.Equals(linuxerr.EPERM, err) {
				t.Errorf("checkVerb(object=%#x, enforce=%v) = %v, want EPERM", obj, enforce, err)
			}
		}
	}
}

// TestCheckVerbAllowsCoreInAuditMode verifies the DEVX fail-closed does not
// spill onto the core namespace: a core-namespace verb must still pass in audit
// mode (enforce off), as the validated RC/GPUDirect data path relies on.
func TestCheckVerbAllowsCoreInAuditMode(t *testing.T) {
	p := NewPolicy() // enforce=false (audit)
	for _, obj := range []uint16{linux.UVERBS_OBJECT_PD, linux.UVERBS_OBJECT_CQ, linux.UVERBS_OBJECT_MR} {
		hdr := &linux.IBUverbsIoctlHdr{ObjectID: obj}
		if err := p.checkVerb(nil, hdr, nil); err != nil {
			t.Errorf("checkVerb(core object=%#x, audit) = %v, want nil", obj, err)
		}
	}
}
