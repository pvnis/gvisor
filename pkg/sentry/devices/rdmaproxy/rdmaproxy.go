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

// Package rdmaproxy proxies the RDMA verbs interface (/dev/infiniband/uverbs*)
// from a gVisor sandbox to the host, by forwarding the self-describing
// RDMA_VERBS_IOCTL command and passing mmap requests (doorbell/BAR pages)
// through to the host device.
//
// It mirrors the device-proxy pattern used by tpuproxy/accel and nvproxy: the
// sandbox opens a virtual char device whose operations are backed by a host fd
// obtained through the dev-gofer. The sysfs topology that libibverbs reads for
// device discovery is built separately (see pkg/rdma and
// pkg/sentry/fsimpl/sys); this package provides the usable verbs data path.
//
// Tenant isolation is enforced on the control path here (see policy.go), per
// docs/gvisor-rdma/ADR-0001 in the vcluster-multitenant repo: the verbs data
// path (post_send via a mapped doorbell) bypasses the sentry by design, but an
// RC QP cannot escape the peer+PD fixed at connection time, so admission
// control over connection setup is sufficient for cross-tenant memory
// isolation.
package rdmaproxy

import (
	"fmt"
	"path"
	"strings"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/devutil"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/fdnotifier"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// uverbsDevice implements vfs.Device for a single /dev/infiniband/uverbs[0-9]+
// host device.
//
// +stateify savable
type uverbsDevice struct {
	// goferName is the path of the device relative to the dev-gofer root
	// (e.g. "infiniband/uverbs0"), used to open the host fd.
	goferName string

	// policy enforces the tenant-isolation control-path rules.
	policy *Policy
}

// Open implements vfs.Device.Open.
func (dev *uverbsDevice) Open(ctx context.Context, mnt *vfs.Mount, vfsd *vfs.Dentry, opts vfs.OpenOptions) (*vfs.FileDescription, error) {
	devClient := devutil.GoferClientFromContext(ctx)
	if devClient == nil {
		log.Warningf("rdmaproxy: dev gofer client is not set in context")
		return nil, linuxerr.ENOENT
	}
	hostFD, err := devClient.OpenAt(ctx, dev.goferName, opts.Flags)
	if err != nil {
		ctx.Warningf("rdmaproxy: failed to open host device %q: %v", dev.goferName, err)
		return nil, err
	}
	fd := &uverbsFD{
		hostFD: int32(hostFD),
		device: dev,
	}
	if err := fd.vfsfd.Init(fd, opts.Flags, auth.CredentialsFromContext(ctx), mnt, vfsd, &vfs.FileDescriptionOptions{
		UseDentryMetadata: true,
		SpecialFile:       true,
	}); err != nil {
		unix.Close(hostFD)
		return nil, err
	}
	if err := fdnotifier.AddFD(int32(hostFD), &fd.queue); err != nil {
		unix.Close(hostFD)
		return nil, err
	}
	fd.memmapFile.SetFD(hostFD)
	return &fd.vfsfd, nil
}

// uverbsDeviceName matches /dev/infiniband/uverbs<N> device paths.
func isUverbsDevicePath(devPath string) bool {
	return strings.HasPrefix(devPath, "/dev/infiniband/uverbs")
}

// RegisterUverbsDevice registers one /dev/infiniband/uverbs* char device,
// identified by its host (major, minor), so that opening it in the sandbox
// proxies to the host. devPath is the in-spec device path, e.g.
// "/dev/infiniband/uverbs0". It is idempotent per (major, minor).
func RegisterUverbsDevice(vfsObj *vfs.VirtualFilesystem, devPath string, major, minor uint32, policy *Policy) error {
	if !isUverbsDevicePath(devPath) {
		return fmt.Errorf("rdmaproxy: not an infiniband uverbs device: %q", devPath)
	}
	if vfsObj.IsDeviceRegistered(vfs.CharDevice, major, minor) {
		return nil
	}
	goferName := strings.TrimPrefix(devPath, "/dev/")
	return vfsObj.RegisterDevice(vfs.CharDevice, major, minor, &uverbsDevice{
		goferName: goferName,
		policy:    policy,
	}, &vfs.RegisterDeviceOptions{
		GroupName: path.Dir(goferName), // "infiniband"
	})
}
