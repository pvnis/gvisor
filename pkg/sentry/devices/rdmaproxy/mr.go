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
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/mm"
)

// Object kinds for keying pinned ranges. MR, CQ and QP handles are independent
// uint32 IDRs, so the kind disambiguates otherwise-colliding handle values.
const (
	pinKindMR = iota + 1
	pinKindCQ
	pinKindQP
)

func pinKey(kind int, handle uint32) uint64 {
	return uint64(kind)<<32 | uint64(handle)
}

// Field offsets within the legacy struct ib_uverbs_reg_mr as it appears in the
// INVOKE_WRITE CORE_IN buffer. The struct's leading __aligned_u64 response field
// is present (rdma-core copies the whole legacy command into CORE_IN; the real
// response is carried separately in CORE_OUT), so the memory fields follow it.
//
//	struct ib_uverbs_reg_mr {
//		__aligned_u64 response;      // off 0
//		__aligned_u64 start;         // off 8
//		__aligned_u64 length;        // off 16
//		__aligned_u64 hca_va;        // off 24
//		__u32 pd_handle;             // off 32
//		__u32 access_flags;          // off 36
//	};
const (
	regMRStartOff  = 8
	regMRLengthOff = 16
	regMRMinLen    = 40
)

// shadowWin is a host virtual-address window built by shadowMapContiguous, to be
// unmapped once the host call has taken its own reference to the pages.
type shadowWin struct {
	addr   uintptr
	length uintptr
}

// vaRestore records a guest virtual address that was rewritten to a host address
// in a command buffer, so it can be restored before the buffer is copied back to
// the sandbox (never leaking a sentry address into guest memory).
type vaRestore struct {
	buf []byte
	off int
	va  uint64
}

// memXlat accumulates the host pins, shadow windows, and address rewrites made
// while translating the guest memory a single verb invocation hands the host
// kernel. pins are retained under the created object's handle on success (or
// discarded on failure); shadows are unmapped after the host call; restores are
// applied before copy-back.
type memXlat struct {
	pins     []mm.PinnedRange
	shadows  []shadowWin
	restores []vaRestore
}

func (x *memXlat) munmapShadows() {
	for _, s := range x.shadows {
		munmapRaw(s.addr, s.length)
	}
}

func (x *memXlat) restoreVAs() {
	for _, r := range x.restores {
		hostarch.ByteOrder.PutUint64(r.buf[r.off:], r.va)
	}
}

// verbMem describes what to do with a verb's translated pins once the handle it
// belongs to is known: retain them under (recordKind, <new handle>), or release
// the pins of a destroyed object (releaseKind, releaseHandle).
type verbMem struct {
	recordKind       int
	recordHandleAttr uint16 // attr carrying the new object handle (CORE_OUT for MR)
	releaseKind      int
	releaseHandle    uint32
	haveRelease      bool
}

// invokeWriteCmd returns the legacy write command number carried by an
// INVOKE_WRITE ioctl (the inline UVERBS_ATTR_WRITE_CMD attribute), and whether
// it was present.
func invokeWriteCmd(attrs []linux.IBUverbsAttr) (uint32, bool) {
	for i := range attrs {
		if attrs[i].AttrID == linux.UVERBS_ATTR_WRITE_CMD {
			return uint32(attrs[i].Data), true
		}
	}
	return 0, false
}

// inlineAttr returns the inline value of the input attribute attrID (e.g. a
// destroy command's object handle), and whether it was present.
func inlineAttr(attrs []linux.IBUverbsAttr, attrID uint16) (uint32, bool) {
	for i := range attrs {
		if attrs[i].AttrID == attrID {
			return uint32(attrs[i].Data), true
		}
	}
	return 0, false
}

// coreBuf returns the sentry buffer of the redirected attribute with the given
// id (CORE_IN / CORE_OUT / UHW_IN), or nil if absent.
func coreBuf(ptrs []ptrAttr, attrID uint16) []byte {
	for i := range ptrs {
		if ptrs[i].attrID == attrID {
			return ptrs[i].buf
		}
	}
	return nil
}

// pinShadow pins a page-aligned guest range and builds a contiguous host-VA
// shadow of it, returning the pinned ranges, the shadow base, and its length.
func pinShadow(ctx context.Context, t *kernel.Task, par hostarch.AddrRange) ([]mm.PinnedRange, uintptr, uintptr, error) {
	prs, err := t.MemoryManager().Pin(ctx, par, hostarch.ReadWrite, false)
	if err != nil {
		mm.Unpin(prs)
		return nil, 0, 0, err
	}
	slen := uintptr(par.Length())
	m, err := shadowMapContiguous(prs, slen)
	if err != nil {
		mm.Unpin(prs)
		return nil, 0, 0, err
	}
	return prs, m, slen, nil
}

// prepareRegMR translates a reg_mr command's guest memory region into a host
// one. It pins the guest pages named by (start, length) in coreIn, builds a
// contiguous host-VA shadow of them, and rewrites coreIn's start field to that
// host address. hca_va is deliberately left as the guest address: the HCA uses
// it as the MR's IOVA, so the guest's own posted addresses continue to index the
// region, while the kernel's get_user_pages (on start) pins the real backing
// pages. The pins are recorded in x for retention over the MR's lifetime.
func (fd *uverbsFD) prepareRegMR(ctx context.Context, t *kernel.Task, coreIn []byte, x *memXlat) error {
	if len(coreIn) < regMRMinLen {
		return linuxerr.EINVAL
	}
	start := hostarch.ByteOrder.Uint64(coreIn[regMRStartOff:])
	length := hostarch.ByteOrder.Uint64(coreIn[regMRLengthOff:])
	if length == 0 {
		return linuxerr.EINVAL
	}
	if _, ok := t.MemoryManager().CheckIORange(hostarch.Addr(start), int64(length)); !ok {
		return linuxerr.EFAULT
	}
	// Pin a page-aligned cover of the region; preserve the start page offset.
	alignedStart := hostarch.Addr(start).RoundDown()
	alignedEnd, ok := hostarch.Addr(start + length).RoundUp()
	if !ok {
		return linuxerr.EINVAL
	}
	par := hostarch.AddrRange{Start: alignedStart, End: alignedEnd}
	prs, m, slen, err := pinShadow(ctx, t, par)
	if err != nil {
		return err
	}
	x.pins = append(x.pins, prs...)
	x.shadows = append(x.shadows, shadowWin{m, slen})
	x.restores = append(x.restores, vaRestore{coreIn, regMRStartOff, start})
	hostarch.ByteOrder.PutUint64(coreIn[regMRStartOff:], uint64(m)+(start-uint64(alignedStart)))
	return nil
}

// translateUHW translates the guest virtual addresses the mlx5 provider embeds
// at the given byte offsets of a driver-private UHW_IN payload (e.g. the CQ/QP
// buffer and doorbell addresses) into pinned host-backed addresses. Each address
// is pinned over the full extent of its containing mapping — the provider's
// buffers carry no explicit length — and the whole mapping is shadowed once,
// deduplicated so multiple fields in one buffer share a shadow. A zero field is
// an unused optional address and is skipped.
func (fd *uverbsFD) translateUHW(ctx context.Context, t *kernel.Task, uhw []byte, offsets []int, x *memXlat) error {
	type win struct {
		vma  hostarch.AddrRange
		base uintptr
	}
	seen := make(map[hostarch.Addr]win)
	for _, off := range offsets {
		if off+8 > len(uhw) {
			continue
		}
		va := hostarch.ByteOrder.Uint64(uhw[off:])
		if va == 0 {
			continue
		}
		vma, ok := t.MemoryManager().MappingExtent(hostarch.Addr(va))
		if !ok {
			return linuxerr.EFAULT
		}
		w, done := seen[vma.Start]
		if !done {
			prs, m, slen, err := pinShadow(ctx, t, vma)
			if err != nil {
				return err
			}
			x.pins = append(x.pins, prs...)
			x.shadows = append(x.shadows, shadowWin{m, slen})
			w = win{vma, m}
			seen[vma.Start] = w
		}
		x.restores = append(x.restores, vaRestore{uhw, off, va})
		hostarch.ByteOrder.PutUint64(uhw[off:], uint64(w.base)+(va-uint64(w.vma.Start)))
	}
	return nil
}

// forceStaticUAR clears the MLX5_LIB_CAP_DYN_UAR capability bit in the mlx5
// provider's alloc-ucontext request carried in the GET_CONTEXT method's UHW_IN,
// forcing the host kernel onto the static single-UAR path. Without this the
// library negotiates dynamic UAR allocation (which gVisor does not proxy) and
// every subsequent create_cq/create_qp fails EINVAL in the kernel's
// lib_uar_dyn branch (see the MLX5_LIB_CAP_DYN_UAR comment in the ABI). The
// original value is recorded in x so it is restored before the buffer is copied
// back, leaving the sandbox's view of its own request unmodified. A no-op when
// the bit is already clear or the payload is too short to contain lib_caps.
func forceStaticUAR(uhw []byte, x *memXlat) {
	if len(uhw) < linux.MLX5_ALLOC_UCONTEXT_MIN_LEN {
		return
	}
	caps := hostarch.ByteOrder.Uint64(uhw[linux.MLX5_ALLOC_UCONTEXT_LIB_CAPS_OFF:])
	if caps&linux.MLX5_LIB_CAP_DYN_UAR == 0 {
		return
	}
	x.restores = append(x.restores, vaRestore{uhw, linux.MLX5_ALLOC_UCONTEXT_LIB_CAPS_OFF, caps})
	hostarch.ByteOrder.PutUint64(uhw[linux.MLX5_ALLOC_UCONTEXT_LIB_CAPS_OFF:], caps&^uint64(linux.MLX5_LIB_CAP_DYN_UAR))
	log.Debugf("rdmaproxy: cleared mlx5 lib_caps DYN_UAR on get_context (forcing static UAR)")
}

// recordObjPins retains prs under (kind, handle) so they can be released on the
// object's destroy or on fd teardown. A pre-existing entry for the same key
// (handle reuse after a missed destroy) is unpinned first.
func (fd *uverbsFD) recordObjPins(kind int, handle uint32, prs []mm.PinnedRange) {
	if len(prs) == 0 {
		return
	}
	fd.mrMu.Lock()
	defer fd.mrMu.Unlock()
	if fd.objPins == nil {
		fd.objPins = make(map[uint64][]mm.PinnedRange)
	}
	k := pinKey(kind, handle)
	if old, ok := fd.objPins[k]; ok {
		mm.Unpin(old)
	}
	fd.objPins[k] = prs
}

// releaseObjPins unpins and forgets the ranges for a destroyed object.
func (fd *uverbsFD) releaseObjPins(kind int, handle uint32) {
	fd.mrMu.Lock()
	defer fd.mrMu.Unlock()
	k := pinKey(kind, handle)
	if prs, ok := fd.objPins[k]; ok {
		mm.Unpin(prs)
		delete(fd.objPins, k)
	}
}

// keepOrphanMRPins retains pins that could not be keyed by a handle until fd
// teardown (should not happen in practice; see caller).
func (fd *uverbsFD) keepOrphanMRPins(prs []mm.PinnedRange) {
	fd.mrMu.Lock()
	defer fd.mrMu.Unlock()
	fd.mrOrphan = append(fd.mrOrphan, prs)
}

// releaseAllMRPins unpins every tracked range; called on fd teardown.
func (fd *uverbsFD) releaseAllMRPins() {
	fd.mrMu.Lock()
	defer fd.mrMu.Unlock()
	for k, prs := range fd.objPins {
		mm.Unpin(prs)
		delete(fd.objPins, k)
	}
	for _, prs := range fd.mrOrphan {
		mm.Unpin(prs)
	}
	fd.mrOrphan = nil
}

// discardPins unpins ranges that could not be associated with an object (e.g.
// the verb failed, or its response did not carry a handle).
func discardPins(prs []mm.PinnedRange) {
	if len(prs) > 0 {
		mm.Unpin(prs)
		log.Debugf("rdmaproxy: discarded %d unassociated pin range(s)", len(prs))
	}
}

// inlineAttrOut returns the inline value the kernel wrote into the output
// attribute attrID of the returned attr array modAttrs (e.g. a newly-created
// object's handle), and whether it was present.
func inlineAttrOut(modAttrs []byte, n int, attrID uint16) (uint32, bool) {
	for i := 0; i < n; i++ {
		off := i * linux.SizeofIBUverbsAttr
		if off+linux.SizeofIBUverbsAttr > len(modAttrs) {
			break
		}
		var a linux.IBUverbsAttr
		a.UnmarshalBytes(modAttrs[off:])
		if a.AttrID == attrID {
			return uint32(a.Data), true
		}
	}
	return 0, false
}

// translateVerbMemory inspects a verb invocation and, for the verbs that hand
// the host kernel guest memory (reg_mr, create_cq, create_qp), translates that
// memory into pinned host-backed addresses recorded in x. It returns how the
// resulting pins should be tracked once the object handle is known, and detects
// the matching destroy verbs so their pins can be released. On error the caller
// must unmap x's shadows and discard its pins.
func (fd *uverbsFD) translateVerbMemory(ctx context.Context, t *kernel.Task, hdr *linux.IBUverbsIoctlHdr, attrs []linux.IBUverbsAttr, ptrs []ptrAttr, x *memXlat) (verbMem, error) {
	var vm verbMem
	switch {
	case hdr.ObjectID == linux.UVERBS_OBJECT_DEVICE && hdr.MethodID == linux.UVERBS_METHOD_GET_CONTEXT:
		// ibv_open_device: the mlx5 alloc-ucontext request rides in UHW_IN. Force
		// the static-UAR path so later create_cq/create_qp do not fail EINVAL in
		// the kernel's lib_uar_dyn branch (gVisor does not proxy dynamic UAR).
		if uhw := coreBuf(ptrs, linux.UVERBS_ATTR_UHW_IN); uhw != nil {
			forceStaticUAR(uhw, x)
		}
	case hdr.ObjectID == linux.UVERBS_OBJECT_DEVICE && hdr.MethodID == linux.UVERBS_METHOD_INVOKE_WRITE:
		wcmd, ok := invokeWriteCmd(attrs)
		if !ok {
			return vm, nil
		}
		switch wcmd {
		case linux.IB_USER_VERBS_CMD_REG_MR:
			coreIn := coreBuf(ptrs, linux.UVERBS_ATTR_CORE_IN)
			if coreIn == nil {
				return vm, linuxerr.EINVAL
			}
			if err := fd.prepareRegMR(ctx, t, coreIn, x); err != nil {
				return vm, err
			}
			vm.recordKind = pinKindMR
			vm.recordHandleAttr = linux.UVERBS_ATTR_CORE_OUT
		case linux.IB_USER_VERBS_CMD_DEREG_MR:
			if coreIn := coreBuf(ptrs, linux.UVERBS_ATTR_CORE_IN); len(coreIn) >= 4 {
				vm.releaseKind = pinKindMR
				vm.releaseHandle = hostarch.ByteOrder.Uint32(coreIn)
				vm.haveRelease = true
			}
		}
	case hdr.ObjectID == linux.UVERBS_OBJECT_CQ && hdr.MethodID == linux.UVERBS_METHOD_CQ_CREATE:
		if uhw := coreBuf(ptrs, linux.UVERBS_ATTR_UHW_IN); uhw != nil {
			if err := fd.translateUHW(ctx, t, uhw, []int{
				linux.MLX5_IB_CREATE_CQ_BUF_ADDR_OFF,
				linux.MLX5_IB_CREATE_CQ_DB_ADDR_OFF,
			}, x); err != nil {
				return vm, err
			}
		}
		vm.recordKind = pinKindCQ
		vm.recordHandleAttr = linux.UVERBS_ATTR_CREATE_CQ_HANDLE
	case hdr.ObjectID == linux.UVERBS_OBJECT_CQ && hdr.MethodID == linux.UVERBS_METHOD_CQ_DESTROY:
		if h, ok := inlineAttr(attrs, linux.UVERBS_ATTR_DESTROY_CQ_HANDLE); ok {
			vm.releaseKind = pinKindCQ
			vm.releaseHandle = h
			vm.haveRelease = true
		}
	case hdr.ObjectID == linux.UVERBS_OBJECT_QP && hdr.MethodID == linux.UVERBS_METHOD_QP_CREATE:
		if uhw := coreBuf(ptrs, linux.UVERBS_ATTR_UHW_IN); uhw != nil {
			if err := fd.translateUHW(ctx, t, uhw, []int{
				linux.MLX5_IB_CREATE_QP_BUF_ADDR_OFF,
				linux.MLX5_IB_CREATE_QP_DB_ADDR_OFF,
				linux.MLX5_IB_CREATE_QP_SQ_BUF_ADDR_OFF,
			}, x); err != nil {
				return vm, err
			}
		}
		vm.recordKind = pinKindQP
		vm.recordHandleAttr = linux.UVERBS_ATTR_CREATE_QP_HANDLE
	case hdr.ObjectID == linux.UVERBS_OBJECT_QP && hdr.MethodID == linux.UVERBS_METHOD_QP_DESTROY:
		if h, ok := inlineAttr(attrs, linux.UVERBS_ATTR_DESTROY_QP_HANDLE); ok {
			vm.releaseKind = pinKindQP
			vm.releaseHandle = h
			vm.haveRelease = true
		}
	}
	return vm, nil
}
