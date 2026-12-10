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

package specutils

import (
	"path"
	"strings"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"gvisor.dev/gvisor/pkg/rdma"
	"gvisor.dev/gvisor/runsc/config"
)

// UverbsDevicesInSpec returns the /dev/infiniband/uverbs* devices listed in
// the OCI spec, in spec order.
func UverbsDevicesInSpec(spec *specs.Spec) []rdma.UverbsSpec {
	if spec.Linux == nil {
		return nil
	}
	var out []rdma.UverbsSpec
	for _, dev := range spec.Linux.Devices {
		if !strings.HasPrefix(dev.Path, "/dev/infiniband/uverbs") {
			continue
		}
		out = append(out, rdma.UverbsSpec{
			Name:  path.Base(dev.Path),
			Major: dev.Major,
			Minor: dev.Minor,
		})
	}
	return out
}

// RDMAEnabled returns true if the sandbox should set up RDMA support.
func RDMAEnabled(spec *specs.Spec, conf *config.Config) bool {
	return conf.RDMAProxy && specHasUverbsDevice(spec)
}

const (
	// annotationRDMATenant carries the sandbox's tenant identity for RDMA
	// connection-setup isolation. It MUST be set by the platform (not by the
	// tenant) — it is the authority the rdmaproxy peer-tenant check trusts.
	//
	// The key is dot-separated (not "dev.gvisor.rdma/tenant") on purpose: CRI
	// filters pod annotations against the runtime handler's pod_annotations
	// allowlist with filepath.Match, whose "*" does NOT cross a "/". The cluster
	// allowlists "dev.gvisor.*" (as nvproxy's dev.gvisor.flag.* annotations rely
	// on), so a "/"-containing key is silently dropped by CRI and never reaches
	// the sandbox spec — leaving isolation inert (a passthrough sandbox). A
	// dot-only key matches the existing allowlist with no containerd reconfig.
	annotationRDMATenant = "dev.gvisor.rdma.tenant"

	// annotationRDMARegistrySocket optionally overrides the host-local path of
	// the node agent socket the rdmaproxy registry client connects to. Dot-form
	// for the same CRI allowlist reason as annotationRDMATenant.
	annotationRDMARegistrySocket = "dev.gvisor.rdma.registry-socket"

	// DefaultRDMARegistrySocket is the default node-agent socket path.
	DefaultRDMARegistrySocket = "/run/rdmaproxy/agent.sock"
)

// RDMATenant returns the platform-asserted tenant identity for the sandbox, or
// "" if unset (single-tenant / connection-setup isolation inactive).
func RDMATenant(spec *specs.Spec) string {
	return spec.Annotations[annotationRDMATenant]
}

// RDMARegistrySocket returns the host-local node-agent socket path the registry
// client connects to (annotation override, else the default).
func RDMARegistrySocket(spec *specs.Spec) string {
	if s := spec.Annotations[annotationRDMARegistrySocket]; s != "" {
		return s
	}
	return DefaultRDMARegistrySocket
}

// specHasUverbsDevice reports whether the spec lists any
// /dev/infiniband/uverbs* device.
func specHasUverbsDevice(spec *specs.Spec) bool {
	if spec.Linux == nil {
		return false
	}
	for _, dev := range spec.Linux.Devices {
		if strings.HasPrefix(dev.Path, "/dev/infiniband/uverbs") {
			return true
		}
	}
	return false
}
