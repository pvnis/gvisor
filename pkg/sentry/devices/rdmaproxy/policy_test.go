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
