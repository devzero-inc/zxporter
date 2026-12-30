// Package goheap measures a Go process's live heap from outside the process,
// the Go analogue of reading a JVM's heap from hsperfdata.
//
// Go publishes nothing outside the process, so nodemon places an eBPF uprobe on
// runtime.(*gcControllerState).resetLive. The GC calls it exactly once per
// cycle, during mark termination with the world stopped, as
// resetLive(&gcController, work.bytesMarked): its second argument is the heap
// this cycle marked live (what runtime/metrics reports as /gc/heap/live:bytes),
// and its receiver holds the effective memory limit and GOGC, however they were
// set (environment, debug.SetMemoryLimit, automemlimit).
//
// The argument registers come from the Go register ABI. The two receiver field
// offsets come from offsetsByMinor, a table generated from DWARF of real builds
// (see offsetsgen). A Go version missing from the table is never probed: its
// layout is unknown, and guessed offsets would report wrong numbers.
//
// Why resetLive and not endCycle: endCycle runs before mark termination
// stores this cycle's result, so heapMarked there still holds the previous
// cycle's live heap. The probe was verified against runtime/metrics on Go 1.21
// through 1.27, stripped and unstripped, on linux/arm64.
package goheap

import (
	"strings"
)

// Offsets are byte offsets of the value fields within runtime.gcControllerState.
type Offsets struct {
	// MemoryLimit is the offset of memoryLimit's int64 value: the effective
	// GOMEMLIMIT in bytes, math.MaxInt64 when no limit is set.
	MemoryLimit uint64
	// GCPercent is the offset of gcPercent's int32 value: the effective GOGC,
	// negative when the collector is off.
	GCPercent uint64
}

// ProbeSymbol is the function the uprobe attaches to.
const ProbeSymbol = "runtime.(*gcControllerState).resetLive"

// OffsetsFor returns the offsets for a Go toolchain version as embedded in a
// binary's build info, with or without the "go" prefix: "go1.26.3",
// "1.26.3", "1.26", "go1.22.5 X:boringcrypto" or "go1.26.9-X:jsonv2": Go
// separates a GOEXPERIMENT suffix with a space or a dash, depending on the
// release. The suffixes are accepted, since no experiment has moved the two
// fields probed (offsets 0 and 8 in every release in the table). Development
// builds and pre-releases are not: their runtime is not the one the table was
// generated from.
func OffsetsFor(goVersion string) (Offsets, bool) {
	minor, ok := goMinor(goVersion)
	if !ok {
		return Offsets{}, false
	}
	o, ok := offsetsByMinor[minor]
	return o, ok
}

// goMinor reduces a release version to its "1.N" key. It rejects anything
// that is not exactly 1.N or 1.N.P (an optional GOEXPERIMENT suffix aside).
func goMinor(v string) (string, bool) {
	v = strings.TrimPrefix(v, "go")
	if i := strings.IndexAny(v, " -"); i >= 0 {
		if !strings.HasPrefix(v[i+1:], "X:") {
			return "", false
		}
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 || len(parts) > 3 || parts[0] != "1" {
		return "", false
	}
	for _, p := range parts[1:] {
		if p == "" || strings.TrimLeft(p, "0123456789") != "" {
			return "", false
		}
	}
	return "1." + parts[1], true
}
