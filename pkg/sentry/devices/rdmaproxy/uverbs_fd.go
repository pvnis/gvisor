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
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/fsutil"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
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
}

// Release implements vfs.FileDescriptionImpl.Release.
func (fd *uverbsFD) Release(context.Context) {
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
		log.Infof("rdmaproxy: refusing unsupported uverbs ioctl %#x on fd %d", cmd, fd.hostFD)
		return 0, linuxerr.ENOTTY
	}
}

// Write implements vfs.FileDescriptionImpl.Write.
//
// The legacy write()-based verbs command interface embeds a userspace response
// pointer at a command-specific offset, which cannot be translated generically
// without a per-command schema. Modern rdma-core on a >=5.something kernel uses
// the RDMA_VERBS_IOCTL path for core verbs, so we fail this closed rather than
// risk forwarding an untranslated pointer. See the package README.
func (fd *uverbsFD) Write(ctx context.Context, src usermem.IOSequence, opts vfs.WriteOptions) (int64, error) {
	log.Infof("rdmaproxy: refusing legacy write() verbs command on fd %d (use the ioctl interface)", fd.hostFD)
	return 0, linuxerr.EOPNOTSUPP
}

// Read implements vfs.FileDescriptionImpl.Read.
//
// uverbs fds are read to drain async/CQ events on some interfaces; that event
// path is not yet proxied, so reads are refused for now.
func (fd *uverbsFD) Read(ctx context.Context, dst usermem.IOSequence, opts vfs.ReadOptions) (int64, error) {
	return 0, linuxerr.EOPNOTSUPP
}
