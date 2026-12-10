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
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"

	"golang.org/x/sys/unix"
)

// RegistryClient is the sentry's view of the per-node RDMA tenant agent. It
// maps QP numbers to tenants so that connection setup (modify_qp→RTR) can be
// admitted only between QPs of the same tenant, on a shared VF with no
// per-tenant VPC. See docs/gvisor-rdma/ADR-0001 ("Peer-tenant resolution").
//
// The write path (Register/Deregister) targets the local node's agent. The read
// path (QueryPeerTenant) passes the peer's GID; the agent resolves dgid→node and
// queries that node's agent. All calls must fail closed: on any error the caller
// refuses the operation being admitted.
type RegistryClient interface {
	// Register records that qpn on this node belongs to tenant. It overwrites
	// any stale entry for qpn, so the mapping always reflects the current owner.
	Register(qpn uint32, tenant string) error
	// Deregister removes qpn's mapping on this node (best-effort cleanup).
	Deregister(qpn uint32) error
	// QueryPeerTenant resolves the tenant owning the remote QP identified by its
	// GID and QP number. found is false if no mapping exists (caller must treat
	// that as deny).
	QueryPeerTenant(dgid []byte, qpn uint32) (tenant string, found bool, err error)
}

// Wire protocol between the sentry and the node agent over a host-local
// SOCK_STREAM Unix socket. Each message is a 4-byte little-endian length prefix
// followed by that many bytes.
//
// Request body: op(1) | qpn(4) | dgidLen(1) | dgid | tenantLen(2) | tenant
// Response body: status(1) | tenantLen(2) | tenant
const (
	regOpRegister   = 1
	regOpDeregister = 2
	regOpQuery      = 3

	regStatusOK       = 0 // query: mapping found; register/deregister: applied
	regStatusNotFound = 1 // query: no mapping (caller denies)
	regStatusError    = 2 // agent-side error (caller denies)

	// maxRegMsg bounds a single framed message to guard against a misbehaving
	// or compromised agent.
	maxRegMsg     = 4096
	maxRegTenant  = 256
	regDGIDLen    = 16
	regReqMinSize = 1 + 4 + 1 + 2
)

// socketRegistryClient talks to the node agent over a host-local Unix socket. It
// dials per call (connection setup is slow, and a fresh connection is robust to
// agent restarts); callers that need lower latency can add pooling later.
type socketRegistryClient struct {
	path string
}

// NewSocketRegistryClient returns a RegistryClient that connects to the node
// agent listening at the given host-local socket path.
func NewSocketRegistryClient(path string) RegistryClient {
	return &socketRegistryClient{path: path}
}

func (c *socketRegistryClient) Register(qpn uint32, tenant string) error {
	_, _, err := c.roundTrip(regOpRegister, qpn, nil, tenant)
	return err
}

func (c *socketRegistryClient) Deregister(qpn uint32) error {
	_, _, err := c.roundTrip(regOpDeregister, qpn, nil, "")
	return err
}

func (c *socketRegistryClient) QueryPeerTenant(dgid []byte, qpn uint32) (string, bool, error) {
	return c.roundTrip(regOpQuery, qpn, dgid, "")
}

// roundTrip encodes and sends one request and decodes the response. tenant is
// returned only for queries; found reports whether a mapping existed.
func (c *socketRegistryClient) roundTrip(op byte, qpn uint32, dgid []byte, tenant string) (string, bool, error) {
	if len(tenant) > maxRegTenant {
		return "", false, linuxerr.EINVAL
	}
	if len(dgid) > regDGIDLen {
		return "", false, linuxerr.EINVAL
	}
	req := encodeRequest(op, qpn, dgid, tenant)

	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		return "", false, err
	}
	defer unix.Close(fd)
	if err := unix.Connect(fd, &unix.SockaddrUnix{Name: c.path}); err != nil {
		return "", false, err
	}
	if err := writeAll(fd, req); err != nil {
		return "", false, err
	}
	resp, err := readFrame(fd)
	if err != nil {
		return "", false, err
	}
	return decodeResponse(resp)
}

func encodeRequest(op byte, qpn uint32, dgid []byte, tenant string) []byte {
	body := make([]byte, 0, regReqMinSize+len(dgid)+len(tenant))
	body = append(body, op)
	var qb [4]byte
	hostarch.ByteOrder.PutUint32(qb[:], qpn)
	body = append(body, qb[:]...)
	body = append(body, byte(len(dgid)))
	body = append(body, dgid...)
	var tl [2]byte
	hostarch.ByteOrder.PutUint16(tl[:], uint16(len(tenant)))
	body = append(body, tl[:]...)
	body = append(body, tenant...)

	frame := make([]byte, 4+len(body))
	hostarch.ByteOrder.PutUint32(frame[:4], uint32(len(body)))
	copy(frame[4:], body)
	return frame
}

func decodeResponse(body []byte) (string, bool, error) {
	if len(body) < 3 {
		return "", false, linuxerr.EINVAL
	}
	status := body[0]
	tl := int(hostarch.ByteOrder.Uint16(body[1:3]))
	if 3+tl > len(body) {
		return "", false, linuxerr.EINVAL
	}
	tenant := string(body[3 : 3+tl])
	switch status {
	case regStatusOK:
		return tenant, true, nil
	case regStatusNotFound:
		return "", false, nil
	default:
		return "", false, linuxerr.EIO
	}
}

// readFrame reads one length-prefixed message.
func readFrame(fd int) ([]byte, error) {
	var lb [4]byte
	if err := readAll(fd, lb[:]); err != nil {
		return nil, err
	}
	n := int(hostarch.ByteOrder.Uint32(lb[:]))
	if n < 0 || n > maxRegMsg {
		return nil, linuxerr.EINVAL
	}
	buf := make([]byte, n)
	if err := readAll(fd, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func writeAll(fd int, b []byte) error {
	for len(b) > 0 {
		n, err := unix.Write(fd, b)
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			return err
		}
		if n <= 0 {
			return linuxerr.EIO
		}
		b = b[n:]
	}
	return nil
}

func readAll(fd int, b []byte) error {
	for len(b) > 0 {
		n, err := unix.Read(fd, b)
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			return err
		}
		if n <= 0 {
			return linuxerr.EIO // short read / EOF before the full frame
		}
		b = b[n:]
	}
	return nil
}
