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
	"unsafe"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/mm"
)

// ioctlInvokeBytes issues ioctl(hostFD, cmd, &buf[0]) on the host. The caller
// must keep buf, and any sentry buffers its contents point to, alive and
// unmoved across this call; they are referenced only for the duration of the
// synchronous syscall.
func ioctlInvokeBytes(hostFD int32, cmd uint32, buf []byte) (uintptr, error) {
	n, _, errno := unix.RawSyscall(unix.SYS_IOCTL, uintptr(hostFD), uintptr(cmd), uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return n, errno
	}
	return n, nil
}

// bufPtrValue returns the address of buf's first byte as a uint64, for storing
// in a field (IBUverbsAttr.Data, or a legacy write() command's response
// pointer) that the host kernel will dereference. buf must be kept alive by the
// caller until the host syscall completes.
func bufPtrValue(buf []byte) uint64 {
	return uint64(uintptr(unsafe.Pointer(&buf[0])))
}

// writeInvokeBytes issues write(hostFD, &buf[0], len(buf)) on the host, for the
// legacy verbs command interface. buf (and any sentry buffer its embedded
// response pointer references) must be kept alive by the caller across the
// call.
func writeInvokeBytes(hostFD int32, buf []byte) (int, error) {
	return unix.Write(int(hostFD), buf)
}

// shadowMapContiguous reserves a PROT_NONE host virtual-address window of length
// bytes and mremaps each pinned range's sentry-internal mapping into it, so the
// (possibly physically-fragmented) guest range becomes a single contiguous host
// VA that backs the same physical pages. It returns the base host address, which
// the caller passes to the host kernel as an MR's `start`: the kernel's
// get_user_pages then pins the real backing pages rather than an unmapped guest
// address. The caller unmaps the window with munmapRaw once the host has taken
// its own page reference, but must keep the PinnedRanges alive for the MR's
// lifetime so the sentry does not relocate the pages under the HCA.
//
// This mirrors tpuproxy/vfio's iommuMapDma (pkg/sentry/devices/tpuproxy/vfio).
func shadowMapContiguous(prs []mm.PinnedRange, length uintptr) (uintptr, error) {
	m, _, errno := unix.RawSyscall6(unix.SYS_MMAP, 0, length, unix.PROT_NONE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS, ^uintptr(0), 0)
	if errno != 0 {
		return 0, errno
	}
	sentryAddr := m
	for _, pr := range prs {
		ims, err := pr.File.MapInternal(memmap.FileRange{Start: pr.Offset, End: pr.Offset + uint64(pr.Source.Length())}, hostarch.ReadWrite)
		if err != nil {
			unix.RawSyscall(unix.SYS_MUNMAP, m, length, 0)
			return 0, err
		}
		for !ims.IsEmpty() {
			im := ims.Head()
			if _, _, errno := unix.RawSyscall6(unix.SYS_MREMAP, im.Addr(), 0, uintptr(im.Len()), linux.MREMAP_MAYMOVE|linux.MREMAP_FIXED, sentryAddr, 0); errno != 0 {
				unix.RawSyscall(unix.SYS_MUNMAP, m, length, 0)
				return 0, errno
			}
			sentryAddr += uintptr(im.Len())
			ims = ims.Tail()
		}
	}
	return m, nil
}

// munmapRaw unmaps a shadow window previously returned by shadowMapContiguous.
func munmapRaw(addr, length uintptr) {
	if addr != 0 {
		unix.RawSyscall(unix.SYS_MUNMAP, addr, length, 0)
	}
}
