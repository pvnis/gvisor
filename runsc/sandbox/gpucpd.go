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

package sandbox

// Registration with gpucpd, the node's GPU control-plane daemon (ADR-0001).
//
// The daemon decides how much GPU memory each sandbox may keep resident and
// how much GPU time it gets, and enacts both itself: memory through the
// kernel's gmem control device, by group id, and time through the driver's
// runlist control, by host pid. Neither needs anything from inside the
// sandbox, so all a sandbox has to do is tell the daemon it exists, which runsc
// does from the host: a Hello when the sandbox's GPUs become known and a
// Goodbye when it is destroyed. The Sentry's part is only to enroll its UVM
// address spaces into the same group, which it derives from the same id.
//
// Registration is fire-and-forget and never blocks a sandbox from starting: a
// sandbox whose daemon is down runs under the static cap the Sentry enrolled
// it with, and the daemon learns of it from the kernel's group list when it
// comes back.

import (
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gvisor.dev/gvisor/pkg/gpusched"
	"gvisor.dev/gvisor/pkg/log"
)

// gpucpdHello is what a sandbox announces about itself.
type gpucpdHello struct {
	containerID string
	groupID     uint64
	gpuUUIDs    []string
	managedCap  uint64
	floor       uint64
	weight      uint64
	sentryPID   int
}

// announceToGpucpd sends a Hello. devices are the names runsc found in the
// spec; they are resolved to GPU UUIDs here, since a UUID is the only name the
// device plugin, the driver and the daemon all agree on.
func announceToGpucpd(socket, id string, pid int, devices []string, managedCap, floor, weight uint64) {
	h := gpucpdHello{
		containerID: id,
		groupID:     gpucpdGroupID(id),
		gpuUUIDs:    gpucpdResolveUUIDs(devices, readNvidiaGPUs(nvidiaProcGPUs)),
		managedCap:  managedCap,
		floor:       floor,
		weight:      weight,
		sentryPID:   pid,
	}
	// A Hello the daemon misses leaves it a kernel group it cannot enforce, so
	// it is worth retrying.
	gpucpdSend(socket, gpucpdEnvelope(1, h.encode()), id, "Hello", 5)
}

// goodbyeToGpucpd tells the daemon the tenant is gone. Registration is
// connectionless, so the end of a tenant has to be said rather than inferred
// from a closed connection.
func goodbyeToGpucpd(socket, id string) {
	var g []byte
	g = gpucpdVarint(g, 1, gpucpdGroupID(id)) // Goodbye.group_id
	// One attempt: a daemon that is down gains nothing from a Goodbye, since
	// it rebuilds its view from the kernel's group list when it comes back,
	// and retrying would only slow every sandbox's teardown.
	gpucpdSend(socket, gpucpdEnvelope(4, g), id, "Goodbye", 1)
}

// gpucpdGroupID replicates nvproxy.gmemGroupID bit-for-bit (FNV-1a 64-bit,
// forced non-zero), so the host names the same kernel gmem group the Sentry
// enrolled.
func gpucpdGroupID(containerID string) uint64 {
	const (
		fnvOffset64 = 14695981039346656037
		fnvPrime64  = 1099511628211
	)
	h := uint64(fnvOffset64)
	for i := 0; i < len(containerID); i++ {
		h ^= uint64(containerID[i])
		h *= fnvPrime64
	}
	if h == 0 {
		h = fnvOffset64
	}
	return h
}

// nvidiaProcGPUs is where the driver describes each GPU it drives, one
// directory per PCI bus ID.
const nvidiaProcGPUs = "/proc/driver/nvidia/gpus"

// nvidiaGPU is what the driver says about one GPU.
type nvidiaGPU struct {
	busID string
	uuid  string
	minor int
}

// readNvidiaGPUs reads every GPU the driver drives, sorted by bus ID. That is
// the order nvidia-smi numbers them in, so a GPU's position in the result is
// its index. It returns nothing, not an error, if there is no driver: the names
// then go out unresolved and the daemon can still tell the GPUs apart.
func readNvidiaGPUs(dir string) []nvidiaGPU {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var gpus []nvidiaGPU
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name(), "information"))
		if err != nil {
			continue
		}
		g := nvidiaGPU{busID: e.Name(), minor: -1}
		for _, line := range strings.Split(string(b), "\n") {
			k, v, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			v = strings.TrimSpace(v)
			switch strings.TrimSpace(k) {
			case "GPU UUID":
				g.uuid = v
			case "Device Minor":
				if m, err := strconv.Atoi(v); err == nil {
					g.minor = m
				}
			}
		}
		if g.uuid != "" {
			gpus = append(gpus, g)
		}
	}
	sort.Slice(gpus, func(i, j int) bool {
		return strings.ToLower(gpus[i].busID) < strings.ToLower(gpus[j].busID)
	})
	return gpus
}

// gpucpdResolveUUIDs turns the names runsc finds GPUs under into UUIDs: a
// device node's minor ("minor:N", from a CRI runtime), an index ("N", from
// Docker's --gpus), "all", or a UUID already (from a device plugin). A name
// that matches no GPU is passed through unchanged rather than dropped, so a
// GPU the daemon cannot identify is still visibly one. The result has no
// duplicates and keeps the order the names came in.
func gpucpdResolveUUIDs(names []string, gpus []nvidiaGPU) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, name := range names {
		switch {
		case name == gpusched.AllDevices:
			if len(gpus) == 0 {
				add(name)
			}
			for _, g := range gpus {
				add(g.uuid)
			}
		case strings.HasPrefix(name, "minor:"):
			add(gpucpdFind(name, gpus, func(g nvidiaGPU, i int) bool {
				return gpusched.MinorName(g.minor) == name
			}))
		case isIndex(name):
			n, _ := strconv.Atoi(name)
			add(gpucpdFind(name, gpus, func(g nvidiaGPU, i int) bool { return i == n }))
		default:
			add(gpucpdFind(name, gpus, func(g nvidiaGPU, i int) bool {
				return strings.EqualFold(g.uuid, name) || strings.EqualFold(g.busID, name)
			}))
		}
	}
	return out
}

func gpucpdFind(name string, gpus []nvidiaGPU, match func(nvidiaGPU, int) bool) string {
	for i, g := range gpus {
		if match(g, i) {
			return g.uuid
		}
	}
	return name
}

func isIndex(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// gpucpdSend dials the daemon's socket and writes one frame: a little-endian
// u32 length and then the payload, as the daemon reads them. It makes up to
// attempts tries, 100ms apart, and then gives up with a warning;
// registration never fails a sandbox.
func gpucpdSend(socket string, payload []byte, id, what string, attempts int) {
	n := uint32(len(payload))
	frame := append([]byte{byte(n), byte(n >> 8), byte(n >> 16), byte(n >> 24)}, payload...)
	var lastErr error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			time.Sleep(100 * time.Millisecond)
		}
		conn, err := net.DialTimeout("unix", socket, 2*time.Second)
		if err != nil {
			lastErr = err
			continue
		}
		_, err = conn.Write(frame)
		conn.Close()
		if err == nil {
			log.Debugf("gpucpd: sandbox %q %s delivered to %s", id, what, socket)
			return
		}
		lastErr = err
	}
	log.Warningf("gpucpd: sandbox %q %s not delivered after %d attempts: %v", id, what, attempts, lastErr)
}

// The rest is a minimal proto3 encoder for the few fields of
// gpucp.registration.v1 that a sandbox sends.

func gpucpdUvarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

// gpucpdVarint appends a varint (wire type 0) field.
func gpucpdVarint(b []byte, field int, v uint64) []byte {
	b = gpucpdUvarint(b, uint64(field)<<3)
	return gpucpdUvarint(b, v)
}

// gpucpdLen appends a length-delimited (wire type 2) field.
func gpucpdLen(b []byte, field int, data []byte) []byte {
	b = gpucpdUvarint(b, uint64(field)<<3|2)
	b = gpucpdUvarint(b, uint64(len(data)))
	return append(b, data...)
}

// encode builds a registration.v1 Hello. proto3 omits zero fields, which the
// daemon reads back as zero: uncapped, default weight, pid unknown.
func (h *gpucpdHello) encode() []byte {
	var b []byte
	b = gpucpdVarint(b, 1, 1)                  // protocol_version
	b = gpucpdLen(b, 2, []byte(h.containerID)) // container_id
	b = gpucpdVarint(b, 3, h.groupID)          // group_id
	for _, u := range h.gpuUUIDs {
		b = gpucpdLen(b, 4, []byte(u)) // gpu_uuid (repeated)
	}
	if h.managedCap > 0 || h.floor > 0 {
		var mem []byte
		if h.managedCap > 0 {
			mem = gpucpdVarint(mem, 1, h.managedCap) // MemSpec.cap
		}
		if h.floor > 0 {
			mem = gpucpdVarint(mem, 2, h.floor) // MemSpec.floor
		}
		b = gpucpdLen(b, 5, mem) // managed
	}
	if h.weight > 0 {
		b = gpucpdVarint(b, 8, h.weight) // weight
	}
	if h.sentryPID > 0 {
		b = gpucpdVarint(b, 10, uint64(h.sentryPID)) // sentry_pid
	}
	return b
}

// gpucpdEnvelope wraps a message in Envelope{oneof msg}: 1 Hello, 4 Goodbye.
func gpucpdEnvelope(field int, msg []byte) []byte {
	return gpucpdLen(nil, field, msg)
}
