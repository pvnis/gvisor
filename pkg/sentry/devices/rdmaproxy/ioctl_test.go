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
	"gvisor.dev/gvisor/pkg/hostarch"
)

func TestIsOutputPtrAttr(t *testing.T) {
	cases := []struct {
		name              string
		obj, method, attr uint16
		want              bool
	}{
		{"qp create resp_qp_num", linux.UVERBS_OBJECT_QP, linux.UVERBS_METHOD_QP_CREATE, linux.UVERBS_ATTR_CREATE_QP_RESP_QP_NUM, true},
		{"qp create resp_cap", linux.UVERBS_OBJECT_QP, linux.UVERBS_METHOD_QP_CREATE, linux.UVERBS_ATTR_CREATE_QP_RESP_CAP, true},
		{"qp create type is input", linux.UVERBS_OBJECT_QP, linux.UVERBS_METHOD_QP_CREATE, linux.UVERBS_ATTR_CREATE_QP_TYPE, false},
		{"qp create handle is idr", linux.UVERBS_OBJECT_QP, linux.UVERBS_METHOD_QP_CREATE, linux.UVERBS_ATTR_CREATE_QP_HANDLE, false},
		{"cq create resp_cqe", linux.UVERBS_OBJECT_CQ, linux.UVERBS_METHOD_CQ_CREATE, linux.UVERBS_ATTR_CREATE_CQ_RESP_CQE, true},
		{"reg_dmabuf_mr resp_lkey", linux.UVERBS_OBJECT_MR, linux.UVERBS_METHOD_REG_DMABUF_MR, linux.UVERBS_ATTR_REG_DMABUF_MR_RESP_LKEY, true},
		{"reg_dmabuf_mr resp_rkey", linux.UVERBS_OBJECT_MR, linux.UVERBS_METHOD_REG_DMABUF_MR, linux.UVERBS_ATTR_REG_DMABUF_MR_RESP_RKEY, true},
		{"reg_dmabuf_mr fd is input", linux.UVERBS_OBJECT_MR, linux.UVERBS_METHOD_REG_DMABUF_MR, linux.UVERBS_ATTR_REG_DMABUF_MR_FD, false},
		{"reg_dmabuf_mr handle is idr", linux.UVERBS_OBJECT_MR, linux.UVERBS_METHOD_REG_DMABUF_MR, linux.UVERBS_ATTR_REG_DMABUF_MR_HANDLE, false},
		{"mr dm_mr_reg not output", linux.UVERBS_OBJECT_MR, linux.UVERBS_METHOD_DM_MR_REG, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isOutputPtrAttr(c.obj, c.method, c.attr); got != c.want {
				t.Errorf("isOutputPtrAttr(%d,%d,%d) = %v, want %v", c.obj, c.method, c.attr, got, c.want)
			}
		})
	}
}

func TestIsFdInAttr(t *testing.T) {
	cases := []struct {
		name              string
		obj, method, attr uint16
		want              bool
	}{
		{"reg_dmabuf_mr fd", linux.UVERBS_OBJECT_MR, linux.UVERBS_METHOD_REG_DMABUF_MR, linux.UVERBS_ATTR_REG_DMABUF_MR_FD, true},
		{"reg_dmabuf_mr pd is not fd", linux.UVERBS_OBJECT_MR, linux.UVERBS_METHOD_REG_DMABUF_MR, linux.UVERBS_ATTR_REG_DMABUF_MR_PD_HANDLE, false},
		{"reg_dmabuf_mr offset is not fd", linux.UVERBS_OBJECT_MR, linux.UVERBS_METHOD_REG_DMABUF_MR, linux.UVERBS_ATTR_REG_DMABUF_MR_OFFSET, false},
		{"plain reg_mr method is not dmabuf", linux.UVERBS_OBJECT_MR, linux.UVERBS_METHOD_DM_MR_REG, linux.UVERBS_ATTR_REG_DMABUF_MR_FD, false},
		{"qp create is not fd", linux.UVERBS_OBJECT_QP, linux.UVERBS_METHOD_QP_CREATE, linux.UVERBS_ATTR_REG_DMABUF_MR_FD, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isFdInAttr(c.obj, c.method, c.attr); got != c.want {
				t.Errorf("isFdInAttr(%d,%d,%d) = %v, want %v", c.obj, c.method, c.attr, got, c.want)
			}
		})
	}
}

func TestOutU32(t *testing.T) {
	buf := make([]byte, 4)
	hostarch.ByteOrder.PutUint32(buf, 0xdeadbeef)
	ptrs := []ptrAttr{
		{attrID: linux.UVERBS_ATTR_CREATE_QP_RESP_CAP, buf: make([]byte, 20)},
		{attrID: linux.UVERBS_ATTR_CREATE_QP_RESP_QP_NUM, buf: buf},
	}
	if v, ok := outU32(ptrs, linux.UVERBS_ATTR_CREATE_QP_RESP_QP_NUM); !ok || v != 0xdeadbeef {
		t.Fatalf("outU32 = %#x,%v; want 0xdeadbeef,true", v, ok)
	}
	if _, ok := outU32(ptrs, 999); ok {
		t.Errorf("outU32 found a missing attr")
	}
	// Too-short buffer is rejected.
	short := []ptrAttr{{attrID: 7, buf: []byte{1, 2}}}
	if _, ok := outU32(short, 7); ok {
		t.Errorf("outU32 accepted a <4-byte buffer")
	}
}
