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
	"fmt"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/fdnotifier"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/fsutil"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/mm"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/sync"
	"gvisor.dev/gvisor/pkg/usermem"
	"gvisor.dev/gvisor/pkg/waiter"
)

// uverbsFD implements vfs.FileDescriptionImpl for /dev/infiniband/uverbs[0-9]+.
//
// uverbsFD is not savable: RDMA objects (QPs/MRs/CQs) hold pinned host memory
// and live hardware resources that we do not checkpoint.
type uverbsFD struct {
	vfsfd vfs.FileDescription
	vfs.FileDescriptionDefaultImpl
	vfs.DentryMetadataFileDescriptionImpl
	vfs.NoLockFD
	memmap.MappableNoTrackMappings

	hostFD     int32
	device     *uverbsDevice
	queue      waiter.Queue
	memmapFile fsutil.MmapNoInternalFile

	// objPins holds the guest memory pinned for each RDMA object (MR region, and
	// the mlx5 CQ/QP buffers+doorbells), keyed by pinKey(kind, kernel handle).
	// Entries are retained for the object's lifetime so the sentry does not
	// relocate pages the HCA is DMAing to/from, and released on the object's
	// destroy or fd teardown. mrOrphan holds pins that could not be keyed. See
	// mr.go.
	mrMu     sync.Mutex
	objPins  map[uint64][]mm.PinnedRange
	mrOrphan [][]mm.PinnedRange
}

// Release implements vfs.FileDescriptionImpl.Release.
func (fd *uverbsFD) Release(context.Context) {
	// Unpin any memory still registered for this context's MRs. The host kernel
	// drops its own umem pins when the uverbs fd closes; this releases the
	// sentry-side pins that kept those pages from being relocated.
	fd.releaseAllMRPins()
	fdnotifier.RemoveFD(fd.hostFD)
	fd.memmapFile.Closer = &fd.memmapFile
	fd.memmapFile.MappableRelease() // eventually closes fd.hostFD
}

// EventRegister implements waiter.Waitable.EventRegister.
func (fd *uverbsFD) EventRegister(e *waiter.Entry) error {
	fd.queue.EventRegister(e)
	if err := fdnotifier.UpdateFD(fd.hostFD); err != nil {
		fd.queue.EventUnregister(e)
		return err
	}
	return nil
}

// EventUnregister implements waiter.Waitable.EventUnregister.
func (fd *uverbsFD) EventUnregister(e *waiter.Entry) {
	fd.queue.EventUnregister(e)
	if err := fdnotifier.UpdateFD(fd.hostFD); err != nil {
		panic(fmt.Sprint("UpdateFD:", err))
	}
}

// Readiness implements waiter.Waitable.Readiness.
func (fd *uverbsFD) Readiness(mask waiter.EventMask) waiter.EventMask {
	return fdnotifier.NonBlockingPoll(fd.hostFD, mask)
}

// Epollable implements vfs.FileDescriptionImpl.Epollable.
func (fd *uverbsFD) Epollable() bool {
	return true
}

// Ioctl implements vfs.FileDescriptionImpl.Ioctl.
func (fd *uverbsFD) Ioctl(ctx context.Context, uio usermem.IO, sysno uintptr, args arch.SyscallArguments) (uintptr, error) {
	cmd := args[1].Uint()

	t := kernel.TaskFromContext(ctx)
	if t == nil {
		panic("Ioctl should be called from a task context")
	}

	switch cmd {
	case linux.RDMA_VERBS_IOCTL:
		return fd.verbsIoctl(ctx, t, args[2].Pointer())
	default:
		// Only the modern self-describing verbs ioctl is proxied. Legacy or
		// unknown ioctls are refused rather than blindly forwarded (forwarding
		// a command with an embedded, untranslated userspace response pointer
		// would corrupt sentry memory).
		log.Warningf("rdmaproxy: refusing unsupported uverbs ioctl %#x on fd %d", cmd, fd.hostFD)
		return 0, linuxerr.ENOTTY
	}
}

// Bounds on a single legacy write() command.
const (
	maxWriteCmd  = 1 << 20 // 1 MiB command buffer
	maxWriteResp = 1 << 20 // 1 MiB response buffer
)

// Write implements vfs.FileDescriptionImpl.Write, forwarding the legacy
// write()-based verbs command interface to the host.
//
// This is the path used by modify_qp (QP state transitions), which has no
// modern ioctl equivalent and is required for connection establishment. For a
// command with output (OutWords > 0) the response is addressed by a userspace
// pointer that is, by the ib_user_verbs.h convention, the first field of the
// command body; we redirect it to a sentry buffer and copy the result back.
//
// Extended (EX) commands use a different response convention and are refused.
// modify_qp also runs through the tenant-isolation policy (GID pinning /
// remote-GID check) before being forwarded.
func (fd *uverbsFD) Write(ctx context.Context, src usermem.IOSequence, opts vfs.WriteOptions) (int64, error) {
	t := kernel.TaskFromContext(ctx)
	if t == nil {
		panic("Write should be called from a task context")
	}
	count := src.NumBytes()
	if count < linux.SizeofIBUverbsCmdHdr {
		return 0, linuxerr.EINVAL
	}
	if count > maxWriteCmd {
		log.Warningf("rdmaproxy: write command of %d bytes exceeds max %d", count, maxWriteCmd)
		return 0, linuxerr.EINVAL
	}
	buf := make([]byte, count)
	if _, err := src.CopyIn(ctx, buf); err != nil {
		return 0, err
	}

	var hdr linux.IBUverbsCmdHdr
	hdr.UnmarshalBytes(buf)
	if hdr.Command&linux.IB_USER_VERBS_CMD_FLAG_EXTENDED != 0 {
		// EX commands prepend an ex-cmd header and address output differently;
		// not supported yet (fail-closed).
		log.Warningf("rdmaproxy: refusing extended write() command %#x on fd %d", hdr.Command, fd.hostFD)
		return 0, linuxerr.EOPNOTSUPP
	}
	cmdNum := hdr.Command & linux.IB_USER_VERBS_CMD_COMMAND_MASK
	bodyOff := linux.SizeofIBUverbsCmdHdr

	// Tenant-isolation admission for QP state transitions.
	if cmdNum == linux.IB_USER_VERBS_CMD_MODIFY_QP && fd.device.policy != nil {
		if err := fd.device.policy.checkModifyQP(buf[bodyOff:]); err != nil {
			return 0, err
		}
	}

	// Redirect the response pointer (first field of the body) to a sentry
	// buffer for commands that produce output.
	var respUserAddr uint64
	var outbuf []byte
	if hdr.OutWords > 0 {
		if len(buf) < bodyOff+8 {
			return 0, linuxerr.EINVAL
		}
		outlen := int(hdr.OutWords) * 4
		if outlen > maxWriteResp {
			return 0, linuxerr.EINVAL
		}
		respUserAddr = hostarch.ByteOrder.Uint64(buf[bodyOff : bodyOff+8])
		outbuf = make([]byte, outlen)
		hostarch.ByteOrder.PutUint64(buf[bodyOff:bodyOff+8], bufPtrValue(outbuf))
	}

	n, err := writeInvokeBytes(fd.hostFD, buf)
	if err != nil {
		return 0, err
	}
	if outbuf != nil && respUserAddr != 0 {
		if _, err := t.CopyOutBytes(hostarch.Addr(respUserAddr), outbuf); err != nil {
			return 0, err
		}
	}
	return int64(n), nil
}

// Read implements vfs.FileDescriptionImpl.Read.
//
// uverbs fds are read to drain async/CQ events on some interfaces; that event
// path is not yet proxied, so reads are refused for now.
func (fd *uverbsFD) Read(ctx context.Context, dst usermem.IOSequence, opts vfs.ReadOptions) (int64, error) {
	return 0, linuxerr.EOPNOTSUPP
}
