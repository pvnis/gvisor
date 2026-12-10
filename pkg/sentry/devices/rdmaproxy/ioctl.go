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
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// fdXlat records an FD-typed input attribute whose guest fd number was replaced
// with the corresponding host fd for the duration of the host ioctl. The file
// reference is held so the host fd stays valid across the call, and the guest
// value is restored before the attrs array is copied back to the sandbox.
type fdXlat struct {
	off     int                  // byte offset of the attribute within the attrs region
	guestFD uint64               // original IBUverbsAttr.Data (guest fd)
	file    *vfs.FileDescription // held reference to the underlying host-backed file
}

// Bounds on a single RDMA_VERBS_IOCTL, to cap sentry memory use and reject
// malformed commands before any allocation proportional to attacker input.
const (
	maxAttrs         = 4096
	maxAttrLen       = 1 << 20  // 1 MiB per pointer attribute
	maxTotalPtrBytes = 32 << 20 // 32 MiB of pointer data per ioctl
)

// ptrAttr records a pointer-typed attribute that was redirected from a guest
// userspace address to a sentry buffer for the duration of the host ioctl —
// either an input/output pointer with Len > 8, or a small (Len <= 8) output
// pointer (see isOutputPtrAttr).
type ptrAttr struct {
	// attrID is the attribute id (IBUverbsAttr.AttrID), used to locate a
	// specific output (e.g. the created QP number) after the call.
	attrID uint16
	// off is the byte offset of this attribute within the attrs region.
	off int
	// userAddr is the original guest pointer (IBUverbsAttr.Data).
	userAddr uint64
	// buf is the sentry-owned copy of the pointed-to data.
	buf []byte
}

// isOutputPtrAttr reports whether (objectID, methodID, attrID) is a
// UVERBS_ATTR_PTR_OUT attribute: a userspace pointer the kernel writes to, even
// when its Len is <= 8. Such attributes must be redirected to a sentry buffer
// (and copied back) rather than treated as an inline value — the Len<=8⇒inline
// heuristic alone mis-handles them. Sourced from the Linux 6.8 uverbs method
// specs (drivers/infiniband/core/uverbs_std_types_*.c).
//
// rdma-core (v50 on the nodes) does not use raw write() for these verbs: it
// tunnels the legacy write commands (query_device, query_port, alloc_pd,
// reg_mr, ...) through UVERBS_OBJECT_DEVICE/INVOKE_WRITE, whose CORE_OUT
// response buffer is handled above. Extend as more ioctl verbs with small
// outputs are exercised (e.g. REG_DMABUF_MR for GPUDirect).
func isOutputPtrAttr(objectID, methodID, attrID uint16) bool {
	// UHW_OUT carries provider-private response data (e.g. mlx5's pdn from
	// alloc_pd, or per-QP driver state) on many methods and is always a
	// PTR_OUT. When it is short (<=8 bytes) the Len>8⇒pointer heuristic would
	// treat it as inline and leak the guest pointer to the host kernel; always
	// redirect it, independent of object/method.
	if attrID == linux.UVERBS_ATTR_UHW_OUT {
		return true
	}
	switch objectID {
	case linux.UVERBS_OBJECT_DEVICE:
		switch methodID {
		case linux.UVERBS_METHOD_INVOKE_WRITE:
			// Tunneled legacy write() verb: CORE_OUT is the response buffer
			// (always a PTR_OUT), often <=8 bytes (e.g. alloc_pd's pd handle).
			return attrID == linux.UVERBS_ATTR_CORE_OUT
		case linux.UVERBS_METHOD_GET_CONTEXT:
			return attrID == linux.UVERBS_ATTR_GET_CONTEXT_NUM_COMP_VECTORS ||
				attrID == linux.UVERBS_ATTR_GET_CONTEXT_CORE_SUPPORT
		case linux.UVERBS_METHOD_QUERY_CONTEXT:
			return attrID == linux.UVERBS_ATTR_QUERY_CONTEXT_NUM_COMP_VECTORS ||
				attrID == linux.UVERBS_ATTR_QUERY_CONTEXT_CORE_SUPPORT
		}
	case linux.UVERBS_OBJECT_QP:
		switch methodID {
		case linux.UVERBS_METHOD_QP_CREATE:
			return attrID == linux.UVERBS_ATTR_CREATE_QP_RESP_QP_NUM ||
				attrID == linux.UVERBS_ATTR_CREATE_QP_RESP_CAP
		case linux.UVERBS_METHOD_QP_DESTROY:
			return attrID == linux.UVERBS_ATTR_DESTROY_QP_RESP
		}
	case linux.UVERBS_OBJECT_CQ:
		switch methodID {
		case linux.UVERBS_METHOD_CQ_CREATE:
			return attrID == linux.UVERBS_ATTR_CREATE_CQ_RESP_CQE
		case linux.UVERBS_METHOD_CQ_DESTROY:
			return attrID == linux.UVERBS_ATTR_DESTROY_CQ_RESP
		}
	case linux.UVERBS_OBJECT_MR:
		switch methodID {
		case linux.UVERBS_METHOD_REG_DMABUF_MR:
			// lkey/rkey are 4-byte PTR_OUT; the Len<=8 heuristic would leak the
			// guest pointer to the host kernel (as with RESP_QP_NUM).
			return attrID == linux.UVERBS_ATTR_REG_DMABUF_MR_RESP_LKEY ||
				attrID == linux.UVERBS_ATTR_REG_DMABUF_MR_RESP_RKEY
		}
	}
	return false
}

// isFdInAttr reports whether (objectID, methodID, attrID) is a
// UVERBS_ATTR_TYPE_FD input: an attribute whose Data holds a *guest* fd number
// (inline, Len 0) that must be translated to the host fd of the underlying
// object before the ioctl is forwarded. Today the only such attribute is the
// dma-buf fd of reg_dmabuf_mr (GPUDirect RDMA), which nvproxy exported via
// NV_ESC_EXPORT_TO_DMABUF_FD and wrapped as a vfs.HostFDProvider. Extend as
// other fd-bearing verbs (completion-channel / async-event fds) are supported.
func isFdInAttr(objectID, methodID, attrID uint16) bool {
	return objectID == linux.UVERBS_OBJECT_MR &&
		methodID == linux.UVERBS_METHOD_REG_DMABUF_MR &&
		attrID == linux.UVERBS_ATTR_REG_DMABUF_MR_FD
}

// verbsIoctl forwards a single RDMA_VERBS_IOCTL from the sandbox to the host.
//
// The verbs ioctl is self-describing: a fixed header followed by NumAttrs
// attributes, each declaring its own length. An attribute whose Len exceeds
// sizeof(Data) (8 bytes) carries a guest pointer to Len bytes; otherwise its
// value is inline in Data. We therefore marshal any verb generically:
//
//  1. copy in the header and the attribute array;
//  2. apply the tenant-isolation policy (control-path admission);
//  3. redirect each pointer attribute to a sentry buffer (copying guest data
//     in), so the host kernel dereferences sentry-valid addresses;
//  4. invoke the ioctl on the host fd with a contiguous [hdr|attrs] buffer;
//  5. on success, copy back the pointer buffers and the attribute array
//     (which may carry inline output handles), after restoring each redirected
//     Data field to its original guest pointer so no sentry address leaks to
//     the sandbox.
//
// Known gaps (see package README): FD_IN/FD_OUT attributes carry guest fd
// numbers that are not translated to host fds, so verbs that reference a
// completion channel / async-event fd are not yet supported; the legacy
// write() command interface is refused.
func (fd *uverbsFD) verbsIoctl(ctx context.Context, t *kernel.Task, argPtr hostarch.Addr) (uintptr, error) {
	var hdr linux.IBUverbsIoctlHdr
	if _, err := hdr.CopyIn(t, argPtr); err != nil {
		return 0, err
	}
	n := int(hdr.NumAttrs)
	if n < 0 || n > maxAttrs {
		log.Warningf("rdmaproxy: rejecting verbs ioctl with %d attrs (max %d)", n, maxAttrs)
		return 0, linuxerr.EINVAL
	}

	// Copy in the attribute array.
	attrsAddr := argPtr + hostarch.Addr(linux.SizeofIBUverbsIoctlHdr)
	attrsBytes := make([]byte, n*linux.SizeofIBUverbsAttr)
	if n > 0 {
		if _, err := t.CopyInBytes(attrsAddr, attrsBytes); err != nil {
			return 0, err
		}
	}
	attrs := make([]linux.IBUverbsAttr, n)
	for i := 0; i < n; i++ {
		attrs[i].UnmarshalBytes(attrsBytes[i*linux.SizeofIBUverbsAttr:])
	}

	// Control-path admission: enforce tenant isolation before touching the
	// host device. See policy.go and docs/gvisor-rdma/ADR-0001.
	if fd.device.policy != nil {
		if err := fd.device.policy.checkVerb(t, &hdr, attrs); err != nil {
			return 0, err
		}
	}

	// Redirect pointer attributes to sentry buffers.
	var ptrs []ptrAttr
	var totalPtr int
	for i := 0; i < n; i++ {
		a := &attrs[i]
		// An inline attribute (Len <= 8) carries its value in Data — unless it
		// is a small output pointer, which must still be redirected so the
		// kernel writes into a sentry buffer rather than a guest address.
		if linux.IBUverbsAttrPtrIsInline(a.Len) && !isOutputPtrAttr(hdr.ObjectID, hdr.MethodID, a.AttrID) {
			continue
		}
		if int(a.Len) > maxAttrLen {
			log.Warningf("rdmaproxy: attr %d len %d exceeds max %d", i, a.Len, maxAttrLen)
			return 0, linuxerr.EINVAL
		}
		totalPtr += int(a.Len)
		if totalPtr > maxTotalPtrBytes {
			return 0, linuxerr.EINVAL
		}
		off := i * linux.SizeofIBUverbsAttr
		buf := make([]byte, int(a.Len))
		if _, err := t.CopyInBytes(hostarch.Addr(a.Data), buf); err != nil {
			return 0, err
		}
		ptrs = append(ptrs, ptrAttr{attrID: a.AttrID, off: off, userAddr: a.Data, buf: buf})
		a.Data = bufPtrValue(buf)
		a.MarshalBytes(attrsBytes[off:])
	}

	// Translate FD-typed input attributes (e.g. reg_dmabuf_mr's dma-buf fd) from
	// the guest fd number to the host fd of the underlying object. The fd is
	// carried inline in Data (Len 0), so the pointer loop above skips it. We hold
	// a reference to each file across the ioctl and restore the guest value on
	// copy-back, so no host fd ever leaks into the sandbox.
	var fdXlats []fdXlat
	releaseFDXlats := func() {
		for _, fx := range fdXlats {
			fx.file.DecRef(ctx)
		}
	}
	for i := 0; i < n; i++ {
		a := &attrs[i]
		if !isFdInAttr(hdr.ObjectID, hdr.MethodID, a.AttrID) {
			continue
		}
		guestFD := int32(a.Data)
		file := t.GetFile(guestFD)
		if file == nil {
			releaseFDXlats()
			return 0, linuxerr.EBADF
		}
		hfp, ok := file.Impl().(vfs.HostFDProvider)
		if !ok {
			file.DecRef(ctx)
			releaseFDXlats()
			log.Warningf("rdmaproxy: fd attr %d (object=%d method=%d) is not a host-backed fd", a.AttrID, hdr.ObjectID, hdr.MethodID)
			return 0, linuxerr.EINVAL
		}
		off := i * linux.SizeofIBUverbsAttr
		fdXlats = append(fdXlats, fdXlat{off: off, guestFD: a.Data, file: file})
		a.Data = uint64(uint32(hfp.HostFD()))
		a.MarshalBytes(attrsBytes[off:])
	}
	defer releaseFDXlats()

	// Connection-setup admission (ADR-0001): modify_qp is tunneled through
	// INVOKE_WRITE, so the same-tenant check at the RTR transition must fire on
	// this ioctl path — checkVerb above does not cover it, and the legacy Write()
	// path is never taken for it. Refuse (do not forward) a cross-tenant or
	// unresolved peer. The command body is CORE_IN, available only now that the
	// pointer attributes have been redirected.
	if fd.device.policy != nil && hdr.ObjectID == linux.UVERBS_OBJECT_DEVICE && hdr.MethodID == linux.UVERBS_METHOD_INVOKE_WRITE {
		if err := fd.device.policy.admitInvokeWrite(attrs, ptrs); err != nil {
			return 0, err
		}
	}

	// Several verbs hand the host kernel guest virtual addresses it cannot pin:
	// reg_mr's region, and the mlx5 provider's CQ/QP buffers+doorbells embedded
	// in UHW_IN. Translate each to a pinned host-backed address and note how the
	// resulting pins should be tracked (released on the object's destroy).
	var xlat memXlat
	vm, xerr := fd.translateVerbMemory(ctx, t, &hdr, attrs, ptrs, &xlat)
	if xerr != nil {
		xlat.munmapShadows()
		discardPins(xlat.pins)
		return 0, xerr
	}

	// Build the contiguous [hdr|attrs] buffer the host kernel expects.
	cmd := make([]byte, linux.SizeofIBUverbsIoctlHdr+len(attrsBytes))
	hdr.MarshalBytes(cmd)
	copy(cmd[linux.SizeofIBUverbsIoctlHdr:], attrsBytes)

	ret, err := ioctlInvokeBytes(fd.hostFD, linux.RDMA_VERBS_IOCTL, cmd)
	// The host has taken (or declined) its own reference to the translated pages
	// during the call, so the contiguous shadow windows are no longer needed.
	xlat.munmapShadows()
	if err != nil {
		// On error the kernel produced no outputs and pinned nothing; drop any
		// pins taken for this failed verb.
		discardPins(xlat.pins)
		return ret, err
	}

	// Restore the guest virtual addresses we substituted with host addresses
	// before copying input buffers back, so a sentry address is never written
	// into (or leaked to) guest memory.
	xlat.restoreVAs()

	// Copy back: the kernel may have written inline output handles into the
	// attrs region and output data into the pointer buffers.
	modAttrs := cmd[linux.SizeofIBUverbsIoctlHdr:]
	// Restore each redirected Data field to its original guest pointer so we
	// never expose a sentry address to the sandbox.
	for _, p := range ptrs {
		var a linux.IBUverbsAttr
		a.UnmarshalBytes(modAttrs[p.off:])
		a.Data = p.userAddr
		a.MarshalBytes(modAttrs[p.off:])
	}
	// Restore FD attributes to their guest fd number. The kernel does not write
	// an input fd attr, but we substituted the host fd and must not surface it.
	for _, fx := range fdXlats {
		var a linux.IBUverbsAttr
		a.UnmarshalBytes(modAttrs[fx.off:])
		a.Data = fx.guestFD
		a.MarshalBytes(modAttrs[fx.off:])
	}
	if n > 0 {
		if _, err := t.CopyOutBytes(attrsAddr, modAttrs); err != nil {
			return 0, err
		}
	}
	for _, p := range ptrs {
		if _, err := t.CopyOutBytes(hostarch.Addr(p.userAddr), p.buf); err != nil {
			return 0, err
		}
	}

	// Register a newly-created QP with the node agent so peers can resolve its
	// tenant at connection setup (ADR-0001). RESP_QP_NUM is a PTR_OUT attribute
	// redirected above, so its sentry buffer now holds the kernel-assigned QPN.
	if fd.device.policy != nil && hdr.ObjectID == linux.UVERBS_OBJECT_QP && hdr.MethodID == linux.UVERBS_METHOD_QP_CREATE {
		if qpn, ok := outU32(ptrs, linux.UVERBS_ATTR_CREATE_QP_RESP_QP_NUM); ok {
			fd.device.policy.RegisterQP(qpn)
		} else {
			log.Warningf("rdmaproxy: create_qp succeeded but RESP_QP_NUM not returned; QP left unregistered (peers will fail closed to it)")
		}
	}
	// NOTE: per-QP deregistration on UVERBS_OBJECT_QP/DESTROY needs a
	// handle→QPN map (destroy carries the object handle, not the QPN); it is
	// hygiene only — overwrite-on-create keeps the mapping correct across QPN
	// reuse, and the agent drops a sandbox's QPs on teardown. Tracked as a
	// follow-up; not required for correctness of the isolation check.

	// Retain the translated pins under the created object's kernel handle (so
	// they are released on its destroy), or release a destroyed object's pins.
	// The MR handle rides in the reg_mr response (CORE_OUT); CQ/QP handles are
	// written inline into the returned HANDLE attribute.
	if vm.recordKind != 0 && len(xlat.pins) > 0 {
		var h uint32
		var ok bool
		if vm.recordHandleAttr == linux.UVERBS_ATTR_CORE_OUT {
			h, ok = outU32(ptrs, linux.UVERBS_ATTR_CORE_OUT)
		} else {
			h, ok = inlineAttrOut(modAttrs, n, vm.recordHandleAttr)
		}
		if ok {
			fd.recordObjPins(vm.recordKind, h, xlat.pins)
		} else {
			// Unreachable in practice (these verbs always return a handle); keep
			// the pages pinned for the fd's lifetime rather than risk the HCA
			// DMAing to relocated memory.
			log.Warningf("rdmaproxy: verb (obj %d method %d) succeeded but no handle returned; pinning for fd lifetime", hdr.ObjectID, hdr.MethodID)
			fd.keepOrphanMRPins(xlat.pins)
		}
	}
	if vm.haveRelease {
		fd.releaseObjPins(vm.releaseKind, vm.releaseHandle)
	}
	return ret, nil
}

// admitInvokeWrite applies connection-setup tenant admission to an INVOKE_WRITE
// verb. rdma-core v50 tunnels modify_qp through INVOKE_WRITE rather than raw
// write(), so the same-tenant check at the RTR transition (ADR-0001) must fire
// here — the legacy Write() path is never taken for it. The modify_qp command
// body is the INVOKE_WRITE CORE_IN buffer. Returns a non-nil error (EPERM) to
// refuse the transition; nil for any other verb or when the policy is a
// passthrough.
func (p *Policy) admitInvokeWrite(attrs []linux.IBUverbsAttr, ptrs []ptrAttr) error {
	wcmd, ok := invokeWriteCmd(attrs)
	if !ok || wcmd != linux.IB_USER_VERBS_CMD_MODIFY_QP {
		return nil
	}
	coreIn := coreBuf(ptrs, linux.UVERBS_ATTR_CORE_IN)
	if coreIn == nil {
		return nil
	}
	return p.checkModifyQP(coreIn)
}

// outU32 returns the uint32 the kernel wrote into the redirected output
// attribute attrID, if present.
func outU32(ptrs []ptrAttr, attrID uint16) (uint32, bool) {
	for _, p := range ptrs {
		if p.attrID == attrID && len(p.buf) >= 4 {
			return hostarch.ByteOrder.Uint32(p.buf[:4]), true
		}
	}
	return 0, false
}
