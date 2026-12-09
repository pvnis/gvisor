# rdmaproxy

`rdmaproxy` makes the RDMA verbs interface (`/dev/infiniband/uverbs*`) usable
from inside a gVisor sandbox by proxying it to the host. It is the "verbs
device proxy" that the `--rdmaproxy` flag's config comment refers to as "still
in development": before this package, `--rdmaproxy` only synthesized the RDMA
**sysfs** topology (`pkg/rdma`, `pkg/sentry/fsimpl/sys/rdma.go`) so libibverbs
could *discover* a device, but the device itself was a dead gofer passthrough
node and every verbs ioctl returned `ENOSYS`.

## Architecture

It mirrors the host-char-device proxy pattern of `tpuproxy/accel` and `nvproxy`:

- `rdmaproxy.go` — registers a virtual char device for each
  `/dev/infiniband/uverbs<N>` (keyed on the host major/minor the device plugin
  injected). `Open` obtains a host fd through the **dev-gofer**
  (`devutil.GoferClient.OpenAt("infiniband/uverbsN")`) and wraps it in a
  `uverbsFD`.
- `uverbs_fd.go` — the `vfs.FileDescriptionImpl`: readiness/epoll via
  `fdnotifier` on the host fd, and `Ioctl` dispatch.
- `ioctl.go` — the core: a **generic marshaller** for `RDMA_VERBS_IOCTL`.
- `uverbs_fd_mmap.go` — passes `mmap` of the uverbs fd through to the host at the
  same offset, so libibverbs/libmlx5 can map the doorbell/BAR/CQ/QP buffer pages
  for the kernel-bypass fast path.
- `policy.go` — the tenant-isolation control-path admission engine.
- `seccomp_filters.go` — the host syscalls the sentry is allowed to make
  (openat, the single verbs ioctl, mmap/munmap/mremap of the device).

### Why a *generic* ioctl marshaller works

Unlike the NVIDIA driver (hundreds of bespoke command structs), the modern
verbs interface is a single self-describing ioctl: a fixed
`ib_uverbs_ioctl_hdr` followed by `NumAttrs` `ib_uverbs_attr` entries, each of
which declares its own length. The kernel's rule is simply: an attribute whose
`Len > sizeof(Data)` (8 bytes) carries a userspace pointer to `Len` bytes;
otherwise the value is inline in `Data`. So we can forward *any* verb without a
per-command schema:

1. copy in the header and attribute array from the sandbox;
2. apply the isolation policy (control-path admission);
3. for each pointer attribute, copy the guest data into a sentry buffer and
   rewrite `Data` to the sentry address, so the host kernel dereferences
   sentry-valid pointers;
4. invoke the ioctl on the host fd with a contiguous `[hdr|attrs]` buffer;
5. on success, copy back the pointer buffers and the attribute array (which may
   carry inline output handles), **after restoring each rewritten `Data` to its
   original guest pointer** so no sentry address ever leaks to the sandbox.

### Why control-path-only isolation is sound

The verbs *data* path (`post_send` via the mapped doorbell) deliberately
bypasses the sentry — that is the whole point of RDMA. The proxy therefore
cannot and does not police individual RDMA reads/writes. It does not need to:
for a reliable-connected (RC) QP the WQE carries no destination (the HCA sends
only to the peer fixed at `modify_qp`), and the remote HCA validates the WQE's
rkey against the protection domain of the QP it is connected to. So if the proxy
guarantees an RC QP can only be connected to a same-tenant endpoint, the
hardware confines every data-path op to that tenant. Cross-tenant memory
isolation thus reduces to control-path admission, which is exactly what this
package sees. Full rationale: `docs/gvisor-rdma/ADR-0001` in the
vcluster-multitenant repo.

## Status — validated vs. pending

**Implemented:**
- Host-fd device proxy chassis (open via dev-gofer, poll, release, mmap).
- Generic `RDMA_VERBS_IOCTL` marshaller with pointer-attr redirection and
  sentry-address-leak prevention on copy-back.
- Legacy `write()` command path (slice 2): forwards non-extended commands to the
  host (e.g. `modify_qp`, which has no ioctl equivalent and is required for QP
  state transitions / connection establishment); for output commands the
  response pointer (first field of the body, per the `ib_user_verbs.h`
  convention) is redirected to a sentry buffer and copied back.
- Policy hooks: reject `RAW_PACKET` QP creation and flow-steering objects;
  per-sandbox MR cap; a default-deny (object, method) allowlist (audit-only by
  default); and **GID isolation on `modify_qp`** (slice 2) — on the RTR
  transition (`IB_QP_AV`) it refuses a remote GID outside the tenant's subnet
  and pins the source GID index to the tenant's. Unit-tested.
- Boot wiring (`createDeviceFile`), seccomp filter + filter-config gate.

**Known gaps (tracked; do not assume end-to-end RDMA yet):**
- **Tenant GID/VLAN config plumbing.** The GID-isolation logic is implemented and
  tested but **inactive until a tenant GID index / subnet is configured** via
  `Policy.SetTenantGID` — which needs the per-tenant GID/VLAN assignment plumbed
  from the pod spec / device assignment (ADR-0001 Action Item 2). Until then
  `modify_qp` is forwarded without GID enforcement (connections work, isolation
  is not yet switched on).
- **FD attributes.** `FD_IN`/`FD_OUT` attributes carry guest fd numbers (e.g.
  completion-channel / async-event fds) that are not translated to host fds, so
  verbs referencing them are not yet supported.
- **Extended (EX) `write()` commands** are refused (their response convention
  differs); non-extended commands are forwarded.
- **Enum verification.** The uverbs object/method/attr/QP-type/command numeric constants
  in `pkg/abi/linux/rdma_user_ioctl.go` are from the UAPI enum order and should
  be re-verified against the target kernel headers; the policy treats them as
  hints over a fail-closed structure, so drift weakens a hint rather than opening
  a hole.
- **Save/restore.** Not supported (live hardware + pinned memory).
- **Hardware end-to-end.** Not yet run on the ConnectX-6 nodes; needs a deployed
  runsc build and is gated behind the node steps in
  `manifests/midori/rdma/README.md`.
