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
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/seccomp"
)

// Filters returns seccomp-bpf rules for the host syscalls the rdmaproxy makes:
// opening the uverbs device through the dev-gofer, forwarding the single verbs
// ioctl, and mapping the hardware doorbell/BAR pages for the kernel-bypass fast
// path.
func Filters() seccomp.SyscallRules {
	return seccomp.MakeSyscallRules(map[uintptr]seccomp.SyscallRule{
		unix.SYS_OPENAT: seccomp.PerArg{
			// The dev-gofer opens /dev/infiniband/uverbs* by a path relative
			// to the gofer's /dev fd; guard O_NOFOLLOW and forbid O_CREAT.
			seccomp.AnyValue{},
			seccomp.AnyValue{},
			seccomp.MaskedEqual(unix.O_CREAT|unix.O_NOFOLLOW, unix.O_NOFOLLOW),
			seccomp.AnyValue{},
		},
		unix.SYS_GETDENTS64: seccomp.MatchAll{},
		// The only ioctl forwarded to the host uverbs fd is the modern verbs
		// ioctl; restrict to exactly that command.
		unix.SYS_IOCTL: seccomp.PerArg{
			seccomp.NonNegativeFD{},
			seccomp.EqualTo(linux.RDMA_VERBS_IOCTL),
		},
		// Forward the legacy write()-based verbs command interface (modify_qp,
		// etc.) to the host uverbs fd; and the registry-client round-trip over
		// the host-local Unix socket to the node agent (write request).
		unix.SYS_WRITE: seccomp.PerArg{
			seccomp.NonNegativeFD{},
		},
		// Registry client: connect to and converse with the node agent over a
		// host-local AF_UNIX stream socket (ADR-0001 peer-tenant resolution).
		unix.SYS_SOCKET: seccomp.PerArg{
			seccomp.EqualTo(unix.AF_UNIX),
			seccomp.EqualTo(unix.SOCK_STREAM),
			seccomp.EqualTo(0),
		},
		unix.SYS_CONNECT: seccomp.PerArg{
			seccomp.NonNegativeFD{},
		},
		unix.SYS_READ: seccomp.PerArg{
			seccomp.NonNegativeFD{},
		},
		unix.SYS_CLOSE: seccomp.PerArg{
			seccomp.NonNegativeFD{},
		},
		// Map the doorbell/BAR/CQ/QP buffer pages of the host uverbs fd.
		unix.SYS_MMAP: seccomp.PerArg{
			seccomp.AnyValue{},
			seccomp.AnyValue{},
			seccomp.AnyValue{}, /* prot: providers use RW and WC combinations */
			seccomp.MaskedEqual(unix.MAP_SHARED, unix.MAP_SHARED),
			seccomp.NonNegativeFD{},
		},
		unix.SYS_MUNMAP: seccomp.MatchAll{},
		unix.SYS_MREMAP: seccomp.PerArg{
			seccomp.AnyValue{},
			seccomp.EqualTo(0), /* old_size */
			seccomp.AnyValue{},
			seccomp.EqualTo(linux.MREMAP_MAYMOVE | linux.MREMAP_FIXED),
			seccomp.AnyValue{},
			seccomp.EqualTo(0),
		},
	})
}
