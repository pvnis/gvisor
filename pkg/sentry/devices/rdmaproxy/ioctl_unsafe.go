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
