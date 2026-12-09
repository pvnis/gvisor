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
)

// Bounds on a single RDMA_VERBS_IOCTL, to cap sentry memory use and reject
// malformed commands before any allocation proportional to attacker input.
const (
	maxAttrs         = 4096
	maxAttrLen       = 1 << 20  // 1 MiB per pointer attribute
	maxTotalPtrBytes = 32 << 20 // 32 MiB of pointer data per ioctl
)

// ptrAttr records a pointer-typed attribute (Len > 8) that was redirected from
// a guest userspace address to a sentry buffer for the duration of the host
// ioctl.
type ptrAttr struct {
	// off is the byte offset of this attribute within the attrs region.
	off int
	// userAddr is the original guest pointer (IBUverbsAttr.Data).
	userAddr uint64
	// buf is the sentry-owned copy of the pointed-to data.
	buf []byte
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
		if linux.IBUverbsAttrPtrIsInline(a.Len) {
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
		ptrs = append(ptrs, ptrAttr{off: off, userAddr: a.Data, buf: buf})
		a.Data = bufPtrValue(buf)
		a.MarshalBytes(attrsBytes[off:])
	}

	// Build the contiguous [hdr|attrs] buffer the host kernel expects.
	cmd := make([]byte, linux.SizeofIBUverbsIoctlHdr+len(attrsBytes))
	hdr.MarshalBytes(cmd)
	copy(cmd[linux.SizeofIBUverbsIoctlHdr:], attrsBytes)

	ret, err := ioctlInvokeBytes(fd.hostFD, linux.RDMA_VERBS_IOCTL, cmd)
	if err != nil {
		// On error the kernel has not produced outputs; leave guest buffers
		// untouched.
		return ret, err
	}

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

	// TODO(rdmaproxy, slice 3): register/deregister the QP with the node agent
	// here so peers can resolve its tenant at connection setup (ADR-0001). On a
	// successful UVERBS_OBJECT_QP/CREATE, read UVERBS_ATTR_CREATE_QP_RESP_QP_NUM
	// and call fd.device.policy.RegisterQP(qpn); on .../DESTROY, map
	// UVERBS_ATTR_DESTROY_QP_HANDLE→qpn and call DeregisterQP. Policy.RegisterQP/
	// DeregisterQP and the registry client are built and unit-tested; this call
	// site is BLOCKED on a prerequisite marshaller fix: RESP_QP_NUM is a 4-byte
	// PTR_OUT attribute, and the current len<=8⇒inline heuristic mis-handles
	// small output pointers (it does not redirect them to a sentry buffer), so
	// the QPN cannot yet be read back correctly. Fixing output-attr handling
	// (which also makes create_qp itself return a correct qp_num to the sandbox)
	// is the next step; see README "Known gaps".
	return ret, nil
}
