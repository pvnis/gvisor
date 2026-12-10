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

// UVERBS_ID_NS_MASK / UVERBS_ID_NS_SHIFT split a uverbs object id (also method
// and attribute ids) into a namespace in the high bits and an index in the low
// bits (ib_user_ioctl_verbs.h). Namespace 0 is the core verbs interface — the
// uverbs_default_objects enum above; any non-zero namespace is driver-specific.
const (
	UVERBS_ID_NS_MASK  = 0xF000
	UVERBS_ID_NS_SHIFT = 12
)

// mlx5 driver-specific objects (enum mlx5_ib_objects, mlx5_user_ioctl_cmds.h),
// all in driver namespace 1. This is the DEVX / direct-firmware interface: it
// creates QPs, flow steering, UARs, etc. directly in firmware, bypassing the
// core verbs surface. It is entirely outside the ADR-0001 isolation model, so
// the rdmaproxy policy refuses the whole driver namespace unconditionally (see
// policy.checkVerb and docs/gvisor-rdma/ADR-0002). Listed here for clarity and
// for the policy tests; the enforcement keys on the namespace, not these ids.
const (
	MLX5_IB_OBJECT_DEVX = (1 << UVERBS_ID_NS_SHIFT) + iota
	MLX5_IB_OBJECT_DEVX_OBJ
	MLX5_IB_OBJECT_DEVX_UMEM
	MLX5_IB_OBJECT_FLOW_MATCHER
	MLX5_IB_OBJECT_DEVX_ASYNC_CMD_FD
	MLX5_IB_OBJECT_DEVX_ASYNC_EVENT_FD
	MLX5_IB_OBJECT_VAR
	MLX5_IB_OBJECT_PP
	MLX5_IB_OBJECT_UAR
	MLX5_IB_OBJECT_STEERING_ANCHOR
)

// Driver-specific udata attributes (UVERBS_UDATA_DRIVER_DATA_NS << NS_SHIFT,
// ib_user_ioctl_cmds.h). These carry provider-private command/response data and
// appear on many methods (e.g. mlx5 returns its pdn from alloc_pd via UHW_OUT).
// UHW_OUT is always a PTR_OUT regardless of object/method, so it must be
// redirected even when short (<=8 bytes), where the inline heuristic fails.
const (
	UVERBS_ATTR_UHW_IN  = 0x1000 // 4096
	UVERBS_ATTR_UHW_OUT = 0x1001 // 4097
)

// Attribute ids for UVERBS_METHOD_INVOKE_WRITE (enum
// uverbs_attrs_invoke_write_cmd_attr_ids, core namespace → literal values).
// rdma-core tunnels the legacy write() verbs (query_device, query_port,
// alloc_pd, reg_mr, ...) through this ioctl rather than write(): CORE_IN is the
// command body, CORE_OUT the response buffer, WRITE_CMD the inline legacy
// command number. CORE_OUT is a PTR_OUT and is frequently <=8 bytes (e.g.
// alloc_pd's 4-byte pd handle), so it must be redirected like any small PTR_OUT.
const (
	UVERBS_ATTR_CORE_IN   = 0
	UVERBS_ATTR_CORE_OUT  = 1
	UVERBS_ATTR_WRITE_CMD = 2
)

// Methods on UVERBS_OBJECT_DEVICE (enum uverbs_methods_device, 6.8 UAPI
// ib_user_ioctl_cmds.h). Verified at runtime against mlx5 + rdma-core 50:
// ibv_open_device issues GET_CONTEXT (=3) on the device object.
const (
	UVERBS_METHOD_INVOKE_WRITE    = 0
	UVERBS_METHOD_INFO_HANDLES    = 1
	UVERBS_METHOD_QUERY_PORT      = 2
	UVERBS_METHOD_GET_CONTEXT     = 3
	UVERBS_METHOD_QUERY_CONTEXT   = 4
	UVERBS_METHOD_QUERY_GID_TABLE = 5
	UVERBS_METHOD_QUERY_GID_ENTRY = 6
)

// PTR_OUT attribute ids on UVERBS_OBJECT_DEVICE methods (core namespace, so the
// wire attr_id equals the bare enum value). GET_CONTEXT/QUERY_CONTEXT share the
// same two small PTR_OUT ids (enum uverbs_attrs_get_context_attr_ids /
// uverbs_attrs_query_context_attr_ids). NUM_COMP_VECTORS (u32) and CORE_SUPPORT
// (u64) are <=8 bytes, so the generic "Len>8 ⇒ pointer" heuristic wrongly
// treats them as inline; isOutputPtrAttr must flag them so they are redirected.
const (
	UVERBS_ATTR_GET_CONTEXT_NUM_COMP_VECTORS = 0 // PTR_OUT u32
	UVERBS_ATTR_GET_CONTEXT_CORE_SUPPORT     = 1 // PTR_OUT u64
	UVERBS_ATTR_GET_CONTEXT_ASYNC_FD         = 2 // FD (optional; not sent by default)

	UVERBS_ATTR_QUERY_CONTEXT_NUM_COMP_VECTORS = 0 // PTR_OUT u32
	UVERBS_ATTR_QUERY_CONTEXT_CORE_SUPPORT     = 1 // PTR_OUT u64
)

// Methods on UVERBS_OBJECT_QP (enum uverbs_methods_qp).
const (
	UVERBS_METHOD_QP_CREATE = iota
	UVERBS_METHOD_QP_DESTROY
)

// Attribute ids on the UVERBS_OBJECT_QP/CREATE method (enum
// uverbs_attrs_create_qp_cmd_attr_ids, ib_user_ioctl_cmds.h; verified against
// the Linux 6.8 UAPI headers). These are core-namespace ids (ns 0), so the wire
// attr_id equals the bare enum value.
const (
	UVERBS_ATTR_CREATE_QP_HANDLE      = 0  // output: new QP object handle (IDR)
	UVERBS_ATTR_CREATE_QP_TYPE        = 9  // input: ib_uverbs_qp_type (CONST_IN)
	UVERBS_ATTR_CREATE_QP_RESP_CAP    = 13 // output: ib_uverbs_qp_cap (PTR_OUT)
	UVERBS_ATTR_CREATE_QP_RESP_QP_NUM = 14 // output: assigned QP number (PTR_OUT)
)

// Attribute ids on UVERBS_OBJECT_QP/DESTROY (enum
// uverbs_attrs_destroy_qp_cmd_attr_ids).
const (
	UVERBS_ATTR_DESTROY_QP_HANDLE = 0 // input object handle (IDR)
	UVERBS_ATTR_DESTROY_QP_RESP   = 1 // output: ib_uverbs_destroy_qp_resp (PTR_OUT)
)

// Methods on UVERBS_OBJECT_CQ (enum uverbs_methods_cq) and the PTR_OUT
// attributes that carry their outputs (uverbs_std_types_cq.c, 6.8).
const (
	UVERBS_METHOD_CQ_CREATE  = 0
	UVERBS_METHOD_CQ_DESTROY = 1

	UVERBS_ATTR_CREATE_CQ_HANDLE   = 0 // output: new CQ object handle (IDR)
	UVERBS_ATTR_CREATE_CQ_RESP_CQE = 6 // output: resize/actual cqe (PTR_OUT)
	UVERBS_ATTR_DESTROY_CQ_HANDLE  = 0 // input object handle (IDR)
	UVERBS_ATTR_DESTROY_CQ_RESP    = 1 // output: ib_uverbs_destroy_cq_resp (PTR_OUT)
)

// Methods on UVERBS_OBJECT_MR (enum uverbs_methods_mr, 6.8 UAPI
// ib_user_ioctl_cmds.h). REG_DMABUF_MR registers GPU (or other dma-buf) memory
// as an MR for GPUDirect RDMA: libibverbs' ibv_reg_dmabuf_mr. Ordinal 4.
const (
	UVERBS_METHOD_DM_MR_REG     = 0
	UVERBS_METHOD_MR_DESTROY    = 1
	UVERBS_METHOD_ADVISE_MR     = 2
	UVERBS_METHOD_QUERY_MR      = 3
	UVERBS_METHOD_REG_DMABUF_MR = 4
)

// Attribute ids for UVERBS_METHOD_REG_DMABUF_MR (enum
// uverbs_attrs_reg_dmabuf_mr_cmd_attr_ids, 6.8 UAPI). The region is described by
// OFFSET/LENGTH/IOVA within the dma-buf (not a CPU VA, so no VA translation is
// needed), and FD is a UVERBS_ATTR_TYPE_FD input carrying the *guest* fd of the
// dma-buf that nvproxy exported via NV_ESC_EXPORT_TO_DMABUF_FD — rdmaproxy
// translates it to the host fd (see ioctl.go isFdInAttr). RESP_LKEY/RESP_RKEY
// are small PTR_OUT (like RESP_QP_NUM) and must be redirected (isOutputPtrAttr).
const (
	UVERBS_ATTR_REG_DMABUF_MR_HANDLE       = 0 // output: new MR object handle (IDR)
	UVERBS_ATTR_REG_DMABUF_MR_PD_HANDLE    = 1 // input: PD object handle (IDR)
	UVERBS_ATTR_REG_DMABUF_MR_OFFSET       = 2 // input: u64 offset into the dma-buf
	UVERBS_ATTR_REG_DMABUF_MR_LENGTH       = 3 // input: u64 length
	UVERBS_ATTR_REG_DMABUF_MR_IOVA         = 4 // input: u64 iova
	UVERBS_ATTR_REG_DMABUF_MR_FD           = 5 // input: dma-buf fd (UVERBS_ATTR_TYPE_FD)
	UVERBS_ATTR_REG_DMABUF_MR_ACCESS_FLAGS = 6 // input: u32 access flags
	UVERBS_ATTR_REG_DMABUF_MR_RESP_LKEY    = 7 // output: u32 lkey (PTR_OUT)
	UVERBS_ATTR_REG_DMABUF_MR_RESP_RKEY    = 8 // output: u32 rkey (PTR_OUT)
)

// Offsets of the guest virtual addresses the mlx5 provider embeds in the
// driver-private UHW_IN payload of create_cq / create_qp (struct
// mlx5_ib_create_cq / mlx5_ib_create_qp, mlx5-abi.h). The host kernel pins each
// via ib_umem_get, so rdmaproxy must translate them to pinned host-backed
// addresses (see mr.go). A zero address means the field is unused and is skipped.
const (
	MLX5_IB_CREATE_CQ_BUF_ADDR_OFF = 0 // __aligned_u64 buf_addr
	MLX5_IB_CREATE_CQ_DB_ADDR_OFF  = 8 // __aligned_u64 db_addr

	MLX5_IB_CREATE_QP_BUF_ADDR_OFF    = 0  // __aligned_u64 buf_addr
	MLX5_IB_CREATE_QP_DB_ADDR_OFF     = 8  // __aligned_u64 db_addr
	MLX5_IB_CREATE_QP_SQ_BUF_ADDR_OFF = 40 // union { __aligned_u64 sq_buf_addr; ... }
)

// MLX5_LIB_CAP_DYN_UAR is a bit in the lib_caps field (enum mlx5_lib_caps,
// mlx5-abi.h) of the mlx5 provider's alloc-ucontext request (struct
// mlx5_ib_alloc_ucontext_req_v2), carried in the GET_CONTEXT method's UHW_IN.
// It tells the kernel the library will allocate UAR (User Access Region) pages
// dynamically: the kernel then allocates NO static UAR at context creation
// (mlx5_ib_alloc_ucontext takes an early `goto uar_done`, leaving
// bfregi.sys_pages empty) and the library must instead supply an explicit
// uar_page_index on every create_cq/create_qp. gVisor does not proxy the
// dynamic-UAR allocation path, so the library never obtains and never passes
// that index, and the host kernel fails create_cq with EINVAL in the
// `else if (context->bfregi.lib_uar_dyn)` branch of create_cq_user(). rdmaproxy
// clears this bit in the GET_CONTEXT request to force the static single-UAR
// path (bfregi.sys_pages[0]), whose BAR mmap the proxy already passes through.
//
// MLX5_ALLOC_UCONTEXT_LIB_CAPS_OFF is the byte offset of lib_caps within the
// UHW_IN driver payload (the __aligned_u64 field at the end of the 32-byte
// req_v2); the provider data begins at offset 0 of UHW_IN (no CORE response
// prefix, unlike an INVOKE_WRITE CORE_IN).
const (
	MLX5_LIB_CAP_DYN_UAR             = 1 << 1
	MLX5_ALLOC_UCONTEXT_LIB_CAPS_OFF = 24
	MLX5_ALLOC_UCONTEXT_MIN_LEN      = 32
)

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

// Legacy write()-based command interface (ib_user_verbs.h). The command number
// occupies the low byte of IBUverbsCmdHdr.Command; the extended (EX) variant
// sets IB_USER_VERBS_CMD_FLAG_EXTENDED and prepends an 8-byte ex-cmd header
// before the command body.
const (
	IB_USER_VERBS_CMD_COMMAND_MASK  = 0xff
	IB_USER_VERBS_CMD_FLAG_EXTENDED = 0x80000000

	// IB_USER_VERBS_CMD_MODIFY_QP is the write() command that transitions a QP
	// between states (RESET→INIT→RTR→RTS). There is no ioctl equivalent (enum
	// uverbs_methods_qp has only CREATE/DESTROY), so modify_qp is always this
	// legacy write() command. The RTR transition carries the peer identity
	// (remote GID + remote QPN) the rdmaproxy isolation policy admits on.
	// Ordinal 26 in the ib_user_verbs.h command enum (verified against the Linux
	// 6.8 UAPI headers). NOTE: rdma-core v50 does not issue this over write();
	// it tunnels it through UVERBS_OBJECT_DEVICE/INVOKE_WRITE (see ioctl.go).
	IB_USER_VERBS_CMD_MODIFY_QP = 26

	// IB_USER_VERBS_CMD_REG_MR / DEREG_MR register and release a memory region.
	// Tunneled through INVOKE_WRITE; reg_mr's start address is a guest VA that
	// rdmaproxy translates to a pinned host-backed address (see mr.go). Ordinals
	// 9 and 13 in the ib_user_verbs.h command enum.
	IB_USER_VERBS_CMD_REG_MR   = 9
	IB_USER_VERBS_CMD_DEREG_MR = 13

	// SizeofIBUverbsExCmdHdr is the size of the extra header that precedes the
	// command body for extended (EX) write commands.
	SizeofIBUverbsExCmdHdr = 8
)

// IB_QP_AV_MASK is the bit in IBUverbsModifyQP.AttrMask indicating the address
// vector (ib_qp_dest) is present (IB_QP_AV from enum ib_qp_attr_mask). Set on
// the RTR transition.
const IB_QP_AV_MASK = 1 << 7

// SizeofIBUverbsModifyQP is the size of the (non-extended) modify_qp command
// body, used for bounds checks before parsing.
const SizeofIBUverbsModifyQP = 112

// IBUverbsQPDest is struct ib_uverbs_qp_dest: an address vector. For RoCE, Dgid
// is the remote GID and SgidIndex selects the local source GID (and thus, under
// a per-tenant GID/VLAN scheme, the tenant identity).
//
// +marshal
type IBUverbsQPDest struct {
	_ structs.HostLayout

	Dgid         [16]uint8
	FlowLabel    uint32
	Dlid         uint16
	Reserved     uint16
	SgidIndex    uint8
	HopLimit     uint8
	TrafficClass uint8
	Sl           uint8
	SrcPathBits  uint8
	StaticRate   uint8
	IsGlobal     uint8
	PortNum      uint8
}

// IBUverbsModifyQP is struct ib_uverbs_modify_qp, the body of a legacy
// MODIFY_QP write() command. The extended variant appends fields after this
// prefix, so parsing this prefix is valid for both.
//
// +marshal
type IBUverbsModifyQP struct {
	_ structs.HostLayout

	Dest             IBUverbsQPDest
	AltDest          IBUverbsQPDest
	QpHandle         uint32
	AttrMask         uint32
	Qkey             uint32
	RqPsn            uint32
	SqPsn            uint32
	DestQpNum        uint32
	QpAccessFlags    uint32
	PkeyIndex        uint16
	AltPkeyIndex     uint16
	QpState          uint8
	CurQpState       uint8
	PathMtu          uint8
	PathMigState     uint8
	EnSqdAsyncNotify uint8
	MaxRdAtomic      uint8
	MaxDestRdAtomic  uint8
	MinRnrTimer      uint8
	PortNum          uint8
	Timeout          uint8
	RetryCnt         uint8
	RnrRetry         uint8
	AltPortNum       uint8
	AltTimeout       uint8
	Reserved         [2]uint8
}
