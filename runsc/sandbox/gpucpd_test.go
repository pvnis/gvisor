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

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// The group id must be the one the Sentry enrolls under. This value was read
// back from a live sandbox's gmem group on hardware.
func TestGpucpdGroupIDMatchesSentry(t *testing.T) {
	const id = "b9f24513207a4111c28e2c3fb3938c26e2d89bf5a3da98669a4f1f1200bccfcc"
	if got, want := gpucpdGroupID(id), uint64(3440698870479440881); got != want {
		t.Errorf("gpucpdGroupID(%q) = %d, want %d", id, got, want)
	}
	if gpucpdGroupID("") == 0 {
		t.Errorf("gpucpdGroupID(\"\") = 0, which the kernel reserves")
	}
}

func writeGPU(t *testing.T, dir, busID, info string) {
	t.Helper()
	d := filepath.Join(dir, busID)
	if err := os.MkdirAll(d, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "information"), []byte(info), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestReadNvidiaGPUs(t *testing.T) {
	dir := t.TempDir()
	// Written out of bus order, with the minors reversed against it, so that
	// sorting by bus ID and matching by minor are both exercised.
	writeGPU(t, dir, "0000:41:00.0", "Model: \t\t NVIDIA T400 4GB\nGPU UUID: \t GPU-bbbb\nDevice Minor: \t 0\n")
	writeGPU(t, dir, "0000:01:00.0", "Model: \t\t NVIDIA T400 4GB\nGPU UUID: \t GPU-aaaa\nDevice Minor: \t 1\n")
	writeGPU(t, dir, "0000:02:00.0", "Model: \t\t no uuid here\n")

	gpus := readNvidiaGPUs(dir)
	want := []nvidiaGPU{
		{busID: "0000:01:00.0", uuid: "GPU-aaaa", minor: 1},
		{busID: "0000:41:00.0", uuid: "GPU-bbbb", minor: 0},
	}
	if !slices.Equal(gpus, want) {
		t.Fatalf("readNvidiaGPUs = %+v, want %+v", gpus, want)
	}
	if got := readNvidiaGPUs(filepath.Join(dir, "missing")); got != nil {
		t.Errorf("readNvidiaGPUs(missing dir) = %+v, want nil", got)
	}
}

func TestGpucpdResolveUUIDs(t *testing.T) {
	gpus := []nvidiaGPU{
		{busID: "0000:01:00.0", uuid: "GPU-aaaa", minor: 1},
		{busID: "0000:41:00.0", uuid: "GPU-bbbb", minor: 0},
	}
	for _, tc := range []struct {
		name  string
		names []string
		gpus  []nvidiaGPU
		want  []string
	}{
		{"minor", []string{"minor:0"}, gpus, []string{"GPU-bbbb"}},
		{"index is bus order", []string{"0"}, gpus, []string{"GPU-aaaa"}},
		{"uuid passes through", []string{"gpu-BBBB"}, gpus, []string{"GPU-bbbb"}},
		{"bus id", []string{"0000:41:00.0"}, gpus, []string{"GPU-bbbb"}},
		{"all", []string{"all"}, gpus, []string{"GPU-aaaa", "GPU-bbbb"}},
		{"duplicates collapse", []string{"minor:1", "0", "GPU-aaaa"}, gpus, []string{"GPU-aaaa"}},
		{"unknown kept", []string{"minor:7", "5", "GPU-zzzz"}, gpus, []string{"minor:7", "5", "GPU-zzzz"}},
		{"no driver", []string{"minor:0", "all"}, nil, []string{"minor:0", "all"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := gpucpdResolveUUIDs(tc.names, tc.gpus); !slices.Equal(got, tc.want) {
				t.Errorf("gpucpdResolveUUIDs(%q) = %q, want %q", tc.names, got, tc.want)
			}
		})
	}
}

// field is one decoded protobuf field: a varint or a byte string.
type field struct {
	num   int
	value uint64
	bytes []byte
}

func decodeFields(t *testing.T, b []byte) []field {
	t.Helper()
	var out []field
	for len(b) > 0 {
		key, n := binary.Uvarint(b)
		if n <= 0 {
			t.Fatalf("bad key in %x", b)
		}
		b = b[n:]
		f := field{num: int(key >> 3)}
		switch key & 7 {
		case 0:
			f.value, n = binary.Uvarint(b)
			b = b[n:]
		case 2:
			l, n := binary.Uvarint(b)
			b = b[n:]
			f.bytes = b[:l]
			b = b[l:]
		default:
			t.Fatalf("unexpected wire type %d", key&7)
		}
		out = append(out, f)
	}
	return out
}

func TestGpucpdHelloEncoding(t *testing.T) {
	h := gpucpdHello{
		containerID: "c1",
		groupID:     1 << 40,
		gpuUUIDs:    []string{"GPU-aaaa", "GPU-bbbb"},
		managedCap:  512 << 20,
		floor:       128 << 20,
		weight:      30,
		sentryPID:   4242,
	}
	env := decodeFields(t, gpucpdEnvelope(1, h.encode()))
	if len(env) != 1 || env[0].num != 1 {
		t.Fatalf("envelope = %+v, want one Hello (field 1)", env)
	}
	got := decodeFields(t, env[0].bytes)
	want := []field{
		{num: 1, value: 1},
		{num: 2, bytes: []byte("c1")},
		{num: 3, value: 1 << 40},
		{num: 4, bytes: []byte("GPU-aaaa")},
		{num: 4, bytes: []byte("GPU-bbbb")},
		{num: 5, bytes: gpucpdVarint(gpucpdVarint(nil, 1, 512<<20), 2, 128<<20)},
		{num: 8, value: 30},
		{num: 10, value: 4242},
	}
	if len(got) != len(want) {
		t.Fatalf("Hello fields = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i].num != want[i].num || got[i].value != want[i].value || !bytes.Equal(got[i].bytes, want[i].bytes) {
			t.Errorf("field %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	// A floor without a cap still sends MemSpec, with only the floor.
	floorOnly := decodeFields(t, (&gpucpdHello{containerID: "c", groupID: 1, floor: 64 << 20}).encode())
	var mem []byte
	for _, f := range floorOnly {
		if f.num == 5 {
			mem = f.bytes
		}
	}
	if !bytes.Equal(mem, gpucpdVarint(nil, 2, 64<<20)) {
		t.Errorf("floor-only MemSpec = %x, want only floor", mem)
	}

	// Zero cap, weight and pid are omitted, as proto3 does.
	bare := decodeFields(t, (&gpucpdHello{containerID: "c", groupID: 1}).encode())
	for _, f := range bare {
		if f.num == 5 || f.num == 8 || f.num == 10 {
			t.Errorf("zero-valued field %d was encoded", f.num)
		}
	}
}

// A Goodbye reaches a listening daemon as one length-prefixed frame.
func TestGpucpdGoodbyeFrame(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "gpucpd.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	got := make(chan []byte, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			got <- nil
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(5 * time.Second))
		var n [4]byte
		if _, err := io.ReadFull(c, n[:]); err != nil {
			got <- nil
			return
		}
		b := make([]byte, binary.LittleEndian.Uint32(n[:]))
		if _, err := io.ReadFull(c, b); err != nil {
			got <- nil
			return
		}
		got <- b
	}()

	goodbyeToGpucpd(sock, "c1")
	b := <-got
	env := decodeFields(t, b)
	if len(env) != 1 || env[0].num != 4 {
		t.Fatalf("envelope = %+v, want one Goodbye (field 4)", env)
	}
	g := decodeFields(t, env[0].bytes)
	if len(g) != 1 || g[0].num != 1 || g[0].value != gpucpdGroupID("c1") {
		t.Errorf("Goodbye = %+v, want group_id %d", g, gpucpdGroupID("c1"))
	}
}
