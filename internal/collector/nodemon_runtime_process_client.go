package collector

import (
	"sync"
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
	// StartTime is the process's start time in clock ticks since boot; with
	// the pid it identifies the process (see gcCycleCounter).
	StartTime        uint64  `json:"start_time,omitempty"`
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
		// (The kept entry's GC count is replaced by the container's, see
		// gcCycleCounter.)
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

// gcCycleStateScrapes is how many scrapes gcCycleCounter remembers a
// container it no longer sees. Counted in scrapes, not time, so it holds at
// any collection frequency; at the 10s default it outlasts about five minutes
// of failed nodemon scrapes.
const gcCycleStateScrapes = 30

// gcCycleMaxProcs bounds the processes gcCycleCounter remembers per
// container. A process is kept for as long as its container is, so one that
// goes unreported for a while and comes back is compared against its last
// count rather than added in full again. A container that keeps starting
// short-lived Go children would grow without bound, so past this many the
// longest-unseen go: exited processes, which never come back (a process is
// keyed by its start time). Processes measured in the current scrape are
// never dropped.
const gcCycleMaxProcs = 256

// gcCycleCounter turns nodemon's per-process GC counts into one counter per
// container that only grows. The index reports one Go process per container,
// and the process with the larger heap can change from one scrape to the
// next; a process can also exit, or a short-lived Go child come and go. So
// the counter adds each measured process's increase since it was last seen,
// and keeps the cycles of processes that have exited. A process is its node,
// pid and start time, so a pid reused by a new process is counted from zero.
// A container is its container ID, so a pod recreated under the same name
// starts its own count. The zero value is ready to use.
type gcCycleCounter struct {
	mu         sync.Mutex
	scrape     uint64
	containers map[gcContainerKey]*gcContainerCount
}

type gcContainerKey struct {
	container string // ContainerID, else namespace/pod/container
	runtime   string
}

func gcContainerKeyOf(m NodemonRuntimeProcessMetrics) gcContainerKey {
	if m.ContainerID != "" {
		return gcContainerKey{m.ContainerID, m.Runtime}
	}
	return gcContainerKey{m.Namespace + "/" + m.Pod + "/" + m.Container, m.Runtime}
}

type gcProcKey struct {
	node  string
	pid   int
	start uint64
}

type gcContainerCount struct {
	total uint64
	seen  uint64 // scrape number
	procs map[gcProcKey]gcProcCount
}

type gcProcCount struct {
	last uint64
	seen uint64
}

// dropLongestUnseen forgets the process seen least recently, never one
// measured in scrape: that one is running, and forgetting it would add its
// whole count again next scrape. It reports whether it dropped one; a
// container running more than gcCycleMaxProcs Go processes at once keeps
// them all.
func (c *gcContainerCount) dropLongestUnseen(scrape uint64) bool {
	var oldest gcProcKey
	found := false
	for pk, p := range c.procs {
		if p.seen < scrape && (!found || p.seen < c.procs[oldest].seen) {
			oldest, found = pk, true
		}
	}
	if found {
		delete(c.procs, oldest)
	}
	return found
}

// apply folds the scrape's measured processes into the per-container totals
// and sets them on index's entries. metrics is every process nodemon
// reported, not only the ones index kept. index's GoHeap values are replaced
// by copies, so the caller's metrics are left alone.
func (g *gcCycleCounter) apply(metrics []NodemonRuntimeProcessMetrics, index map[gpuContainerKey][]NodemonRuntimeProcessMetrics) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.containers == nil {
		g.containers = map[gcContainerKey]*gcContainerCount{}
	}
	g.scrape++
	// Forget first: a container unseen for gcCycleStateScrapes starts over.
	for ck, c := range g.containers {
		if g.scrape-c.seen > gcCycleStateScrapes {
			delete(g.containers, ck)
		}
	}
	for _, m := range metrics {
		if m.GoHeap == nil {
			continue
		}
		ck := gcContainerKeyOf(m)
		c := g.containers[ck]
		if c == nil {
			c = &gcContainerCount{procs: map[gcProcKey]gcProcCount{}}
			g.containers[ck] = c
		}
		pk := gcProcKey{m.NodeName, m.PidHost, m.GoHeap.StartTime}
		cur := m.GoHeap.GCCyclesTotal
		if prev, ok := c.procs[pk]; ok && cur >= prev.last {
			c.total += cur - prev.last
		} else {
			// New, or nodemon's own count restarted (nodemon restarted).
			c.total += cur
		}
		c.procs[pk] = gcProcCount{last: cur, seen: g.scrape}
		c.seen = g.scrape
	}
	for _, c := range g.containers {
		for len(c.procs) > gcCycleMaxProcs && c.dropLongestUnseen(g.scrape) {
		}
	}
	for _, entries := range index {
		for i, e := range entries {
			if c := g.containers[gcContainerKeyOf(e)]; c != nil && e.GoHeap != nil {
				heap := *e.GoHeap
				heap.GCCyclesTotal = c.total
				entries[i].GoHeap = &heap
			}
		}
	}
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
	// GCCyclesTotal counts the GC cycles of the container's measured Go
	// processes, those that have exited included, since zxporter first saw
	// them; it only grows (see gcCycleCounter).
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
