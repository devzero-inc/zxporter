package collector

import (
	"time"
)

// NodemonRuntimeProcessMetrics represents a single generic-runtime detection
// entry (.NET, Go, GraalVM native-image, Python, Ruby, Deno, Bun) returned in
// the "runtimes" bucket of the nodemon GET /container/runtime-metrics endpoint.
// Mirrors nodemon.RuntimeProcessMetric but is defined here to avoid importing
// the nodemon package.
type NodemonRuntimeProcessMetrics struct {
	Runtime     string `json:"runtime"`
	NodeName    string `json:"node_name"`
	Pod         string `json:"pod"`
	Namespace   string `json:"namespace"`
	Container   string `json:"container"`
	ContainerID string `json:"container_id"`
	PidHost     int    `json:"pid_host"`
	PidNS       int    `json:"pid_ns"`

	Version       string `json:"version,omitempty"`
	VersionSource string `json:"version_source,omitempty"`

	RawCmdline string `json:"raw_cmdline,omitempty"`

	// GoEnv mirrors nodemon.GoEnv: set only for runtime "go" when nodemon
	// could read the process's environ, nil when that is unknown.
	GoEnv *RuntimeGoEnv `json:"go_env,omitempty"`

	// GoHeap mirrors nodemon's goheap.GoHeap: set only for runtime "go" when
	// nodemon's eBPF Go heap probe is enabled and has seen a GC cycle of the
	// process, nil when that is unknown.
	GoHeap *NodemonGoHeap `json:"go_heap,omitempty"`

	Timestamp time.Time `json:"timestamp"`
}

// NodemonGoHeap is a Go process's heap as nodemon's eBPF probe on the Go GC
// measured it, in nodemon's response shape.
type NodemonGoHeap struct {
	GCCyclesTotal    uint64  `json:"gc_cycles_total"`
	LiveHeapMaxBytes *uint64 `json:"live_heap_max_bytes,omitempty"`
	MemoryLimitBytes int64   `json:"memory_limit_bytes"`
	GCPercent        int32   `json:"gc_percent"`
}

// RuntimeGoEnv is the GOMEMLIMIT / GOGC a Go process started with, read by
// nodemon from /proc/<pid>/environ and validated there against the syntax the
// Go runtime accepts. An empty field means the variable is not set (or holds a
// value the runtime ignores). The keys keep the env var names in both the
// nodemon response and the snapshot sent to dakr.
//
// It is not stripped when env var collection is disabled (see StripEnvVars):
// like the parsed JVM flags, it carries only a validated number or "off".
type RuntimeGoEnv struct {
	GOMEMLIMIT string `json:"GOMEMLIMIT,omitempty"`
	GOGC       string `json:"GOGC,omitempty"`
}

// IndexRuntimeProcessMetricsByContainer indexes generic-runtime metrics by
// (pod, container, namespace). Unlike the JVM/Node.js indexes, the value is a
// slice — a single container can legitimately host processes of more than one
// runtime (e.g. a Python entrypoint that spawns a Go sidecar binary).
func IndexRuntimeProcessMetricsByContainer(metrics []NodemonRuntimeProcessMetrics) map[gpuContainerKey][]NodemonRuntimeProcessMetrics {
	index := make(map[gpuContainerKey][]NodemonRuntimeProcessMetrics)
	for _, m := range metrics {
		key := gpuContainerKey{Pod: m.Pod, Container: m.Container, Namespace: m.Namespace}
		// Keep one entry per runtime per container — multiple processes of the
		// same runtime in one container add no signal. On collision prefer an
		// entry with a resolved version: /proc walk order is arbitrary, and a
		// container can host e.g. a versionless wrapper process alongside the
		// real, resolvable worker.
		// Prefer, too, an entry carrying a Go heap measurement (which implies
		// a resolved version: the probe needs one), so a container whose Go
		// wrapper runs a Go worker reports the worker's heap whatever the
		// walk order. Of two measured processes keep the larger live heap.
		replaced := false
		duplicate := false
		for i, existing := range index[key] {
			if existing.Runtime == m.Runtime {
				duplicate = true
				if (existing.Version == "" && m.Version != "") || preferGoHeap(m.GoHeap, existing.GoHeap) {
					index[key][i] = m
					replaced = true
				}
				break
			}
		}
		if !duplicate && !replaced {
			index[key] = append(index[key], m)
		}
	}
	return index
}

// preferGoHeap reports whether candidate is a better Go heap measurement for a
// container than current: any measurement over none, else the larger live
// heap in the interval.
func preferGoHeap(candidate, current *NodemonGoHeap) bool {
	switch {
	case candidate == nil:
		return false
	case current == nil:
		return true
	case candidate.LiveHeapMaxBytes == nil:
		return false
	case current.LiveHeapMaxBytes == nil:
		return true
	default:
		return *candidate.LiveHeapMaxBytes > *current.LiveHeapMaxBytes
	}
}

// ContainerRuntimeProcess is the per-runtime detection attached to
// ContainerMetricsSnapshot.RuntimeProcesses.
type ContainerRuntimeProcess struct {
	Runtime       string `json:"runtime"`
	Version       string `json:"version,omitempty"`
	VersionSource string `json:"versionSource,omitempty"`
	RawCmdline    string `json:"rawCmdline,omitempty"`
	// GoEnv is absent when nodemon could not read the process's environ (or the
	// runtime is not Go), and an empty object when it could and neither
	// variable is set.
	GoEnv *RuntimeGoEnv `json:"goEnv,omitempty"`
	// GoHeap is absent when the Go heap probe has no measurement for the
	// container (probe disabled, unsupported Go version, no GC seen yet).
	GoHeap *RuntimeGoHeap `json:"goHeap,omitempty"`
}

// RuntimeGoHeap is a Go process's heap as measured by nodemon's eBPF probe on
// the Go GC, in the snapshot sent to dakr.
type RuntimeGoHeap struct {
	// GCCyclesTotal counts GC cycles since the probe attached; cumulative.
	GCCyclesTotal uint64 `json:"gcCyclesTotal"`
	// LiveHeapMaxBytes is the largest live heap a GC cycle marked in nodemon's
	// last 30s interval; absent when no cycle ran in it.
	LiveHeapMaxBytes *uint64 `json:"liveHeapMaxBytes,omitempty"`
	// MemoryLimitBytes is the effective GOMEMLIMIT (math.MaxInt64 = none),
	// including a limit set in code.
	MemoryLimitBytes int64 `json:"memoryLimitBytes"`
	// GCPercent is the effective GOGC; negative means off.
	GCPercent int32 `json:"gcPercent"`
}

// RuntimeProcessesFromNodemon converts the generic-runtime metric entries for a
// container into the snapshot attachment shape.
func RuntimeProcessesFromNodemon(metrics []NodemonRuntimeProcessMetrics) []ContainerRuntimeProcess {
	out := make([]ContainerRuntimeProcess, 0, len(metrics))
	for _, m := range metrics {
		out = append(out, ContainerRuntimeProcess{
			Runtime:       m.Runtime,
			Version:       m.Version,
			VersionSource: m.VersionSource,
			RawCmdline:    m.RawCmdline,
			GoEnv:         m.GoEnv,
			GoHeap:        runtimeGoHeapFromNodemon(m.GoHeap),
		})
	}
	return out
}

func runtimeGoHeapFromNodemon(h *NodemonGoHeap) *RuntimeGoHeap {
	if h == nil {
		return nil
	}
	return &RuntimeGoHeap{
		GCCyclesTotal:    h.GCCyclesTotal,
		LiveHeapMaxBytes: h.LiveHeapMaxBytes,
		MemoryLimitBytes: h.MemoryLimitBytes,
		GCPercent:        h.GCPercent,
	}
}
