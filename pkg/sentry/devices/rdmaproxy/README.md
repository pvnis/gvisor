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
otherwise the value is inline in `Data`. So we can forward *most* verbs without a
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

**The `Len` heuristic and output attributes.** The `Len > 8 ⇒ pointer` rule is
correct for *inputs* (rdma-core inlines small input values into `Data`), but
**not** for *outputs*: a `PTR_OUT` attribute (e.g.
`UVERBS_ATTR_CREATE_QP_RESP_QP_NUM`, 4 bytes) always carries a userspace pointer
the kernel writes to, even when `Len ≤ 8`. So the marshaller consults a small
`isOutputPtrAttr(object, method, attr)` table (sourced from the Linux 6.8 uverbs
method specs) and redirects those too, regardless of `Len`. This makes
`create_qp` return a correct `qp_num` (and is what lets the proxy read it back
to register the QP). The table currently covers the ioctl verbs with small
outputs that the RC flow uses (QP/CQ create+destroy); write()-based verbs
(`alloc_pd`, `reg_mr`) return outputs via the write() response pointer instead.
Extend the table for other ioctl verbs (e.g. `REG_DMABUF_MR` for GPUDirect).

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
  **unconditionally refuse the entire driver-specific (mlx5 DEVX) object
  namespace** — always on, not gated on the audit/enforce switch, because DEVX
  bypasses the core-verbs isolation model (ADR-0002 Action Item 0); per-sandbox
  MR cap; a default-deny core (object, method) allowlist (audit-only by default).
- **Connection-setup tenant isolation (slice 3), the primary control on a flat
  VPC:** on `modify_qp`→RTR (`IB_QP_AV`), `checkModifyQP` resolves the peer's
  tenant from `(dgid, dest_qp_num)` via the per-node agent and refuses unless it
  matches the sandbox's own tenant (fail-closed on error/unknown). The registry
  client (`registry.go`, host-local Unix socket, `RegisterQP`/`DeregisterQP`/
  `QueryPeerTenant`), the `Policy` wiring (`SetRegistry`, platform-asserted
  tenant), and the boot plumbing (OCI annotation `dev.gvisor.rdma.tenant` →
  `SetRegistry`) are built and **unit-tested** (same-tenant allow, cross-tenant
  deny, unknown/error fail-closed, register/deregister).
- **create_qp QPN registration is wired:** on a successful ioctl `create_qp`, the
  proxy reads `RESP_QP_NUM` (via the output-attr handling above) and calls
  `RegisterQP`, so the node agent learns `QPN→tenant`. The per-node agent lives
  in `manifests/midori/rdma/agent` (vcluster-multitenant repo).
- The slice-2 **GID-subnet check + sgid pinning** remain in tree but are
  **superseded/dormant** on the flat VPC (a GID identifies a node, not a tenant);
  kept for a future per-tenant GID.
- Boot wiring (`createDeviceFile`), seccomp filter + filter-config gate.

**Known gaps (tracked; do not assume end-to-end RDMA yet):**
- **Per-QP deregistration on destroy** is not wired (destroy carries the object
  handle, not the QPN, so it needs a handle→QPN map). This is hygiene only:
  overwrite-on-create keeps the mapping correct across QPN reuse, and the agent
  drops a sandbox's QPs on teardown. Tracked as a follow-up.
- **Output-attr table coverage.** `isOutputPtrAttr` covers the RC-flow ioctl
  verbs (QP/CQ create+destroy). Extend for other ioctl verbs with small outputs
  (e.g. `REG_DMABUF_MR` for GPUDirect) as they are exercised.
- **Node agent.** The per-node DaemonSet (in-memory `QPN→tenant` table, `node→GID`
  directory, agent↔agent query) is a separate component not in this repo; the
  sentry speaks to it over the host-local socket. See ADR-0001 Action Item 2.
- **Output-attribute handling.** See the marshaller limitation above — needed for
  `create_qp`/`create_cq`/`reg_mr` outputs and QPN registration.
- **FD attributes.** `FD_IN` attributes carry a guest fd number that is
  translated to the host fd of the underlying object (see `isFdInAttr` /
  `fdXlat` in `ioctl.go`): the dma-buf fd of `reg_dmabuf_mr` (GPUDirect RDMA) is
  supported — nvproxy exports GPU memory as a dma-buf fd
  (`NV_ESC_EXPORT_TO_DMABUF_FD`) wrapped as a `vfs.HostFDProvider`, and
  rdmaproxy recovers the host fd for the host ioctl, restoring the guest value
  on copy-back so no host fd leaks. Other fd-bearing verbs (completion-channel /
  async-event `FD_IN`/`FD_OUT`) extend the same table as they are exercised.
- **Extended (EX) `write()` commands** are refused (their response convention
  differs); non-extended commands are forwarded.
- **Enum verification.** The uverbs object/method/attr/QP-type/command numeric
  constants in `pkg/abi/linux/rdma_user_ioctl.go` were **verified against the
  Linux 6.8 UAPI headers** (which fixed two earlier guesses: `QP_TYPE` attr id is
  9 not 1, and `MODIFY_QP` command is 26 not 18). Re-verify if targeting a
  different kernel; the policy treats them as hints over a fail-closed structure.
- **Save/restore.** Not supported (live hardware + pinned memory).
- **Hardware end-to-end.** Not yet run on the ConnectX-6 nodes; needs a deployed
  runsc build and is gated behind the node steps in
  `manifests/midori/rdma/README.md`.
