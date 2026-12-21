package collector

import (
	"encoding/json"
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
func TestIndexRuntimeProcessMetricsByContainer_KeepsTheGoProcessWithTheBestHeapMeasurement(t *testing.T) {
	small, big := uint64(10), uint64(20)
	entry := func(cmd, version string, heap *NodemonGoHeap) NodemonRuntimeProcessMetrics {
		return NodemonRuntimeProcessMetrics{Runtime: "go", Pod: "p", Container: "c", Namespace: "n", RawCmdline: cmd, Version: version, GoHeap: heap}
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
			assert.Equal(t, tc.want, entries[0].RawCmdline)
		})
	}
}
