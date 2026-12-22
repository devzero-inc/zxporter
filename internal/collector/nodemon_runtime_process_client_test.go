package collector

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/devzero-inc/zxporter/internal/nodemon"
	"github.com/devzero-inc/zxporter/internal/nodemon/goheap"
)

// The Go env travels nodemon -> zxporter -> dakr as JSON through three structs
// in two packages; this pins each hop's keys against nodemon's own type.
func TestRuntimeProcessesFromNodemon_CarriesGoEnvFromNodemonIntoTheSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name  string
		goEnv *nodemon.GoEnv
		want  string
	}{
		{
			name:  "both values",
			goEnv: &nodemon.GoEnv{GOMEMLIMIT: "1800MiB", GOGC: "off"},
			want:  `[{"runtime":"go","version":"go1.26.0","goEnv":{"GOMEMLIMIT":"1800MiB","GOGC":"off"}}]`,
		},
		{
			name:  "environ read, neither set",
			goEnv: &nodemon.GoEnv{},
			want:  `[{"runtime":"go","version":"go1.26.0","goEnv":{}}]`,
		},
		{
			name:  "environ unreadable: same payload as before goEnv existed",
			goEnv: nil,
			want:  `[{"runtime":"go","version":"go1.26.0"}]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fromNodemon, err := json.Marshal(nodemon.RuntimeProcessMetric{
				Runtime: "go", Version: "go1.26.0", GoEnv: tc.goEnv,
			})
			require.NoError(t, err)
			var received NodemonRuntimeProcessMetrics
			require.NoError(t, json.Unmarshal(fromNodemon, &received))

			toDakr, err := json.Marshal(RuntimeProcessesFromNodemon([]NodemonRuntimeProcessMetrics{received}))
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(toDakr))
		})
	}
}

// The Go heap travels the same three hops; the nodemon keys are snake_case,
// the snapshot's camelCase.
func TestRuntimeProcessesFromNodemon_CarriesGoHeapFromNodemonIntoTheSnapshot(t *testing.T) {
	live := uint64(50 << 20)
	for _, tc := range []struct {
		name string
		heap *goheap.GoHeap
		want string
	}{
		{
			name: "a GC in the interval",
			heap: &goheap.GoHeap{GCCyclesTotal: 7, LiveHeapMaxBytes: &live, MemoryLimitBytes: 1 << 30, GCPercent: 100},
			want: `[{"runtime":"go","goHeap":{"gcCyclesTotal":7,"liveHeapMaxBytes":52428800,"memoryLimitBytes":1073741824,"gcPercent":100}}]`,
		},
		{
			name: "no GC in the interval, GOGC off",
			heap: &goheap.GoHeap{GCCyclesTotal: 7, MemoryLimitBytes: 9223372036854775807, GCPercent: -1},
			want: `[{"runtime":"go","goHeap":{"gcCyclesTotal":7,"memoryLimitBytes":9223372036854775807,"gcPercent":-1}}]`,
		},
		{
			name: "not measured: same payload as before goHeap existed",
			want: `[{"runtime":"go"}]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fromNodemon, err := json.Marshal(nodemon.RuntimeProcessMetric{Runtime: "go", GoHeap: tc.heap})
			require.NoError(t, err)
			var received NodemonRuntimeProcessMetrics
			require.NoError(t, json.Unmarshal(fromNodemon, &received))

			toDakr, err := json.Marshal(RuntimeProcessesFromNodemon([]NodemonRuntimeProcessMetrics{received}))
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(toDakr))
		})
	}
}

// One entry per runtime per container: of two Go processes, the one with a
// heap measurement wins whatever the /proc walk order, then the larger heap.
// The container's GC count only grows, whichever process the index reports
// and whatever processes come and go between scrapes.
func TestGCCycleCounter_KeepsTheContainersGCCountGrowing(t *testing.T) {
	small, big := uint64(10), uint64(20)
	type proc struct {
		id     string // container ID
		pid    int
		start  uint64
		cycles uint64
		live   *uint64
	}
	scrapes := []struct {
		name  string
		after int // scrapes with nothing measured before this one
		procs []proc
		want  uint64
	}{
		{name: "two workers", procs: []proc{{"c1", 1, 100, 1000, &big}, {"c1", 2, 100, 20, &small}}, want: 1020},
		{name: "the other one has the larger heap", procs: []proc{{"c1", 1, 100, 1001, &small}, {"c1", 2, 100, 25, &big}}, want: 1026},
		{name: "the same nodemon result scraped again", procs: []proc{{"c1", 1, 100, 1001, &small}, {"c1", 2, 100, 25, &big}}, want: 1026},
		{name: "a short-lived child joins", procs: []proc{{"c1", 1, 100, 1002, &big}, {"c1", 2, 100, 25, nil}, {"c1", 3, 100, 4, &small}}, want: 1031},
		{name: "the child and a worker exit", procs: []proc{{"c1", 2, 100, 27, &big}}, want: 1033},
		{name: "after failed scrapes", after: 3, procs: []proc{{"c1", 2, 100, 28, &big}}, want: 1034},
		{name: "pid 2 reused by a new process with fewer cycles", procs: []proc{{"c1", 2, 200, 3, &big}}, want: 1037},
		{name: "pid 2 reused again, by one with more cycles", procs: []proc{{"c1", 2, 300, 40, &big}}, want: 1077},
		{name: "a stale snapshot of the pod's previous container", procs: []proc{{"c0", 9, 50, 500, &big}, {"c1", 2, 300, 41, &small}}, want: 1078},
		{name: "pid 1 alone, for longer than a container is kept", procs: []proc{{"c1", 1, 100, 1010, &big}}, want: 1086},
		{name: "pid 2, unreported meanwhile, is back", after: 0, procs: []proc{{"c1", 1, 100, 1010, &big}, {"c1", 2, 300, 42, &small}}, want: 1087},
		{name: "unseen for longer than the state is kept", after: gcCycleStateScrapes + 1, procs: []proc{{"c1", 2, 300, 45, &big}}, want: 45},
	}
	var g gcCycleCounter
	key := gpuContainerKey{Pod: "p", Container: "c", Namespace: "n"}
	for _, sc := range scrapes {
		for range sc.after {
			g.apply(nil, map[gpuContainerKey][]NodemonRuntimeProcessMetrics{})
		}
		if strings.HasPrefix(sc.name, "pid 1 alone") {
			// The container stays reported, through pid 1 only.
			only := []NodemonRuntimeProcessMetrics{{
				Runtime: "go", NodeName: "n1", Pod: "p", Container: "c", Namespace: "n", ContainerID: "c1", PidHost: 1,
				GoHeap: &NodemonGoHeap{StartTime: 100, GCCyclesTotal: 1002},
			}}
			for range gcCycleStateScrapes + 1 {
				g.apply(only, IndexRuntimeProcessMetricsByContainer(only))
			}
		}
		var metrics []NodemonRuntimeProcessMetrics
		for _, p := range sc.procs {
			metrics = append(metrics, NodemonRuntimeProcessMetrics{
				Runtime: "go", NodeName: "n1", Pod: "p", Container: "c", Namespace: "n", ContainerID: p.id, PidHost: p.pid, Version: "1.26.0",
				GoHeap: &NodemonGoHeap{StartTime: p.start, GCCyclesTotal: p.cycles, LiveHeapMaxBytes: p.live, MemoryLimitBytes: 1, GCPercent: 100},
			})
		}
		index := IndexRuntimeProcessMetricsByContainer(metrics)
		// The index keeps one entry per name; report the live container's.
		for i, e := range index[key] {
			if e.ContainerID == "c0" {
				for _, m := range metrics {
					if m.ContainerID == "c1" {
						index[key][i] = m
					}
				}
			}
		}
		g.apply(metrics, index)
		require.Len(t, index[key], 1, sc.name)
		assert.Equal(t, sc.want, index[key][0].GoHeap.GCCyclesTotal, sc.name)
		assert.Equal(t, sc.procs[len(sc.procs)-1].cycles, metrics[len(metrics)-1].GoHeap.GCCyclesTotal, "%s: the caller's metrics are not modified", sc.name)
	}
}

func TestIndexRuntimeProcessMetricsByContainer_KeepsTheGoProcessWithTheBestHeapMeasurement(t *testing.T) {
	small, big := uint64(10), uint64(20)
	entry := func(id, version string, heap *NodemonGoHeap) NodemonRuntimeProcessMetrics {
		return NodemonRuntimeProcessMetrics{Runtime: "go", Pod: "p", Container: "c", Namespace: "n", ContainerID: id, Version: version, GoHeap: heap}
	}
	for _, tc := range []struct {
		name  string
		first NodemonRuntimeProcessMetrics
		then  NodemonRuntimeProcessMetrics
		want  string
	}{
		{"measured after unmeasured", entry("wrapper", "1.26.0", nil), entry("worker", "1.26.0", &NodemonGoHeap{}), "worker"},
		{"unmeasured after measured", entry("worker", "1.26.0", &NodemonGoHeap{}), entry("wrapper", "1.26.0", nil), "worker"},
		{"larger live heap after smaller", entry("a", "1.26.0", &NodemonGoHeap{LiveHeapMaxBytes: &small}), entry("b", "1.26.0", &NodemonGoHeap{LiveHeapMaxBytes: &big}), "b"},
		{"smaller live heap after larger", entry("a", "1.26.0", &NodemonGoHeap{LiveHeapMaxBytes: &big}), entry("b", "1.26.0", &NodemonGoHeap{LiveHeapMaxBytes: &small}), "a"},
		{"no GC this interval after a GC", entry("a", "1.26.0", &NodemonGoHeap{LiveHeapMaxBytes: &small}), entry("b", "1.26.0", &NodemonGoHeap{}), "a"},
		{"versioned after versionless, neither measured", entry("a", "", nil), entry("b", "1.26.0", nil), "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := IndexRuntimeProcessMetricsByContainer([]NodemonRuntimeProcessMetrics{tc.first, tc.then})
			entries := got[gpuContainerKey{Pod: "p", Container: "c", Namespace: "n"}]
			require.Len(t, entries, 1)
			assert.Equal(t, tc.want, entries[0].ContainerID)
		})
	}
}

// A container that keeps starting short-lived Go children holds at most
// gcCycleMaxProcs of them, forgetting the longest-unseen (exited) first,
// while its count keeps every one's cycles.
func TestGCCycleCounter_BoundsTheProcessesRememberedPerContainer(t *testing.T) {
	var g gcCycleCounter
	for pid := 1; pid <= gcCycleMaxProcs+10; pid++ {
		m := []NodemonRuntimeProcessMetrics{
			{Runtime: "go", Pod: "p", Container: "c", Namespace: "n", ContainerID: "c1", PidHost: 1, GoHeap: &NodemonGoHeap{StartTime: 1, GCCyclesTotal: 7}},
			{Runtime: "go", Pod: "p", Container: "c", Namespace: "n", ContainerID: "c1", PidHost: 1000 + pid, GoHeap: &NodemonGoHeap{StartTime: uint64(pid), GCCyclesTotal: 1}},
		}
		g.apply(m, IndexRuntimeProcessMetricsByContainer(m))
	}
	c := g.containers[gcContainerKey{"c1", "go"}]
	require.NotNil(t, c)
	assert.Len(t, c.procs, gcCycleMaxProcs)
	assert.Contains(t, c.procs, gcProcKey{pid: 1, start: 1}, "the long-running process reported every scrape is kept")
	assert.NotContains(t, c.procs, gcProcKey{pid: 1001, start: 1}, "the first child, long gone, is forgotten")
	assert.Equal(t, uint64(7+gcCycleMaxProcs+10), c.total)
}

// More Go processes running at once than the cap: none is forgotten, so none
// is counted in full twice.
func TestGCCycleCounter_KeepsEveryProcessOfTheCurrentScrape(t *testing.T) {
	var g gcCycleCounter
	scrape := func(cycles uint64) uint64 {
		var m []NodemonRuntimeProcessMetrics
		for pid := 1; pid <= gcCycleMaxProcs+5; pid++ {
			m = append(m, NodemonRuntimeProcessMetrics{
				Runtime: "go", Pod: "p", Container: "c", Namespace: "n", ContainerID: "c1", PidHost: pid,
				GoHeap: &NodemonGoHeap{StartTime: 1, GCCyclesTotal: cycles},
			})
		}
		index := IndexRuntimeProcessMetricsByContainer(m)
		g.apply(m, index)
		return index[gpuContainerKey{Pod: "p", Container: "c", Namespace: "n"}][0].GoHeap.GCCyclesTotal
	}
	n := uint64(gcCycleMaxProcs + 5)
	assert.Equal(t, 10*n, scrape(10))
	assert.Equal(t, 11*n, scrape(11), "each process adds one cycle, none its whole count")
}
