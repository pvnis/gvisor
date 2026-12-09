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

package linux

import "structs"

// RDMA / InfiniBand uverbs userspace ABI.
//
// Sources (Linux UAPI):
//   include/uapi/rdma/rdma_user_ioctl_cmds.h  (ioctl hdr/attr, RDMA_VERBS_IOCTL)
//   include/uapi/rdma/ib_user_ioctl_cmds.h    (default object/method ids)
//   include/uapi/rdma/ib_user_verbs.h         (legacy write() cmd hdr, qp types)
//
// The modern verbs interface is a single self-describing ioctl
// (RDMA_VERBS_IOCTL) carrying a header plus a flexible array of attributes.
// Because each attribute declares its own length, the proxy can marshal any
// verb generically (see pkg/sentry/devices/rdmaproxy): an attribute whose Len
// exceeds sizeof(Data) (8) carries a userspace pointer to Len bytes; otherwise
// the value is stored inline in Data.

// RDMA_IOCTL_MAGIC is the ioctl type (magic) for the RDMA uverbs interface.
const RDMA_IOCTL_MAGIC = 0x1b

// Sizes of the fixed-layout uverbs ioctl structures, in bytes.
const (
	SizeofIBUverbsIoctlHdr = 24
	SizeofIBUverbsAttr     = 16
	SizeofIBUverbsCmdHdr   = 8
)

// RDMA_VERBS_IOCTL is the single ioctl command used by the modern verbs
// interface: _IOWR(RDMA_IOCTL_MAGIC, 1, struct ib_uverbs_ioctl_hdr).
var RDMA_VERBS_IOCTL = IOWR(RDMA_IOCTL_MAGIC, 0x01, SizeofIBUverbsIoctlHdr)

// IBUverbsIoctlHdr is struct ib_uverbs_ioctl_hdr. It is immediately followed in
// memory by NumAttrs IBUverbsAttr entries (a C flexible array member).
//
// +marshal
type IBUverbsIoctlHdr struct {
	_ structs.HostLayout

	// Length is the total byte length of the hdr plus all attributes.
	Length uint16
	// ObjectID selects the uverbs object namespace (see UVERBS_OBJECT_*).
	ObjectID uint16
	// MethodID selects the method within the object (see UVERBS_METHOD_*).
	MethodID uint16
	// NumAttrs is the number of trailing IBUverbsAttr entries.
	NumAttrs  uint16
	Reserved1 uint64
	// DriverID identifies the hardware driver (RDMA_DRIVER_*); 0 = unknown.
	DriverID  uint32
	Reserved2 uint32
}

// IBUverbsAttr is struct ib_uverbs_attr: one attribute of a verbs ioctl.
//
// Data is a union. For PTR_IN/PTR_OUT attributes with Len > 8 it holds a
// userspace pointer to Len bytes; for Len <= 8 the attribute value is inline.
// For FD_IN/FD_OUT it holds a signed fd (data_s64). For IDR/handle attributes
// it holds the (small, inline) object handle.
//
// +marshal slice:IBUverbsAttrSlice
type IBUverbsAttr struct {
	_ structs.HostLayout

	// AttrID is the command-specific attribute type (UVERBS_ATTR_*).
	AttrID uint16
	// Len is meaningful for pointer/array attributes only.
	Len uint16
	// Flags is a combination of UVERBS_ATTR_F_*.
	Flags uint16
	// AttrData is the struct{u8 elem_id; u8 reserved}/reserved union.
	AttrData uint16
	// Data is the union described above.
	Data uint64
}

// UVERBS_ATTR_F_* attribute flags.
const (
	UVERBS_ATTR_F_MANDATORY    = 1 << 0
	UVERBS_ATTR_F_VALID_OUTPUT = 1 << 1
)

// uverbsAttrPtrIsInline reports whether an attribute of the given length stores
// its value inline in Data (true) rather than via a userspace pointer (false).
// Mirrors the kernel's uverbs_attr_ptr_is_inline().
func uverbsAttrPtrIsInline(length uint16) bool {
	return length <= 8
}

// IBUverbsAttrPtrIsInline is the exported form of uverbsAttrPtrIsInline.
func IBUverbsAttrPtrIsInline(length uint16) bool {
	return uverbsAttrPtrIsInline(length)
}

// IBUverbsCmdHdr is struct ib_uverbs_cmd_hdr, the header of the legacy write()
// based command interface. The proxy does not forward this path (the response
// pointer is embedded at a command-specific offset and cannot be translated
// generically); it is defined for recognition/diagnostics only.
//
// +marshal
type IBUverbsCmdHdr struct {
	_ structs.HostLayout

	Command  uint32
	InWords  uint16
	OutWords uint16
}

// Default uverbs object ids (enum uverbs_default_objects). These index the
// object namespace used by ObjectID in IBUverbsIoctlHdr.
//
// NOTE: these values are from the Linux UAPI enum order and must be kept in
// sync with include/uapi/rdma/ib_user_ioctl_cmds.h. The rdmaproxy policy
// engine treats them as advisory hints layered on top of a default-deny
// allowlist, so a drift here weakens a hint but does not open the allowlist.
const (
	UVERBS_OBJECT_DEVICE = iota
	UVERBS_OBJECT_PD
	UVERBS_OBJECT_COMP_CHANNEL
	UVERBS_OBJECT_CQ
	UVERBS_OBJECT_QP
	UVERBS_OBJECT_SRQ
	UVERBS_OBJECT_AH
	UVERBS_OBJECT_MR
	UVERBS_OBJECT_MW
	UVERBS_OBJECT_FLOW
	UVERBS_OBJECT_XRCD
	UVERBS_OBJECT_RWQ_IND_TBL
	UVERBS_OBJECT_WQ
	UVERBS_OBJECT_FLOW_ACTION
	UVERBS_OBJECT_DM
	UVERBS_OBJECT_COUNTERS
	UVERBS_OBJECT_ASYNC_EVENT
)

// Methods on UVERBS_OBJECT_QP (enum uverbs_methods_qp).
const (
	UVERBS_METHOD_QP_CREATE = iota
	UVERBS_METHOD_QP_DESTROY
)

// UVERBS_ATTR_CREATE_QP_TYPE is the attribute id carrying the QP type on the
// UVERBS_OBJECT_QP/CREATE method (enum uverbs_attrs_create_qp_cmd_attr_ids).
// Verify against ib_user_ioctl_cmds.h before relying on it for enforcement.
const UVERBS_ATTR_CREATE_QP_TYPE = 1

// ib_uverbs_qp_type values (enum ib_uverbs_qp_type). RAW_PACKET lets userspace
// send/receive arbitrary link-layer frames and is rejected by the rdmaproxy
// isolation policy.
const (
	IB_UVERBS_QPT_RC         = 2
	IB_UVERBS_QPT_UC         = 3
	IB_UVERBS_QPT_UD         = 4
	IB_UVERBS_QPT_RAW_PACKET = 8
	IB_UVERBS_QPT_XRC_INI    = 9
	IB_UVERBS_QPT_XRC_TGT    = 10
	IB_UVERBS_QPT_DRIVER     = 0xff
)
