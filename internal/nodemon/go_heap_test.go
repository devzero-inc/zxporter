package nodemon

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/devzero-inc/zxporter/internal/nodemon/goheap"
)

// fakeGoHeapTracker records what the collector asked for and answers from heaps.
type fakeGoHeapTracker struct {
	heaps    map[int]goheap.GoHeap
	procs    []goheap.Process
	complete []bool
	during   func() // runs inside Update
}

func (f *fakeGoHeapTracker) Update(procs []goheap.Process, complete bool) map[int]goheap.GoHeap {
	f.procs = procs
	f.complete = append(f.complete, complete)
	if f.during != nil {
		f.during()
	}
	return f.heaps
}

func (f *fakeGoHeapTracker) Stats() goheap.Stats { return goheap.Stats{} }

// collectorWithRuntimes returns a collector whose build yields metrics and
// buildErr, and the fake tracker it reports Go heaps from.
func collectorWithRuntimes(t *testing.T, metrics []RuntimeProcessMetric, buildErr error) (*RuntimeCollector, *fakeGoHeapTracker) {
	t.Helper()
	c := NewRuntimeCollector("node-1", nil, testr.New(t))
	c.procRoot = t.TempDir()
	c.buildJVM = func(context.Context, []JavaProcess, *PodContainerIndex, string, logr.Logger) ([]JVMMetric, error) {
		return nil, nil
	}
	c.buildRuntime = func(_ context.Context, _ []RuntimeProcess, _ *PodContainerIndex, _ string, cache map[string]versionResolveInfo, _ logr.Logger) ([]RuntimeProcessMetric, map[string]versionResolveInfo, error) {
		return metrics, cache, buildErr
	}
	tracker := &fakeGoHeapTracker{}
	c.goHeap = tracker
	return c, tracker
}

func TestRuntimeCollector_Collect_AttachesGoHeapToGoEntriesOnly(t *testing.T) {
	live := uint64(64 << 20)
	heap := goheap.GoHeap{GCCyclesTotal: 12, LiveHeapMaxBytes: &live, MemoryLimitBytes: 1 << 30, GCPercent: 100}
	c, tracker := collectorWithRuntimes(t, []RuntimeProcessMetric{
		{Runtime: runtimeNameGo, PidHost: 10},
		{Runtime: runtimeNameGo, PidHost: 11}, // not measured
		{Runtime: runtimeNamePython, PidHost: 12},
	}, nil)
	// The tracker answering for a non-Go pid must not put a Go heap on it.
	tracker.heaps = map[int]goheap.GoHeap{10: heap, 12: heap}

	c.Collect(context.Background())

	assert.Equal(t, []goheap.Process{
		{Pid: 10, Exe: filepath.Join(c.procRoot, "10", "exe")},
		{Pid: 11, Exe: filepath.Join(c.procRoot, "11", "exe")},
	}, tracker.procs)
	assert.Equal(t, []bool{true}, tracker.complete)

	got, err := c.QueryRuntimeMetrics(context.Background())
	require.NoError(t, err)
	require.Len(t, got.Runtimes, 3)
	assert.Equal(t, &heap, got.Runtimes[0].GoHeap)
	assert.Nil(t, got.Runtimes[1].GoHeap)
	assert.Nil(t, got.Runtimes[2].GoHeap)

	// The snapshot is a copy: a caller editing it leaves the cache alone.
	snap, _ := c.QueryRuntimeSnapshot()
	*snap.Runtimes[0].GoHeap.LiveHeapMaxBytes = 1
	again, _ := c.QueryRuntimeSnapshot()
	assert.Equal(t, uint64(64<<20), *again.Runtimes[0].GoHeap.LiveHeapMaxBytes)
}

// A cycle cut short lists only some processes; the tracker is told, so it
// does not detach the probes of the ones not reached.
func TestRuntimeCollector_Collect_TellsTheGoHeapTrackerAboutAnIncompleteCycle(t *testing.T) {
	c, tracker := collectorWithRuntimes(t, []RuntimeProcessMetric{{Runtime: runtimeNameGo, PidHost: 10}}, context.DeadlineExceeded)

	c.Collect(context.Background())

	assert.Equal(t, []bool{false}, tracker.complete)
	assert.Len(t, tracker.procs, 1)
}

func TestRuntimeProcessMetric_GoHeapJSON(t *testing.T) {
	live := uint64(52428800)
	for _, tc := range []struct {
		name string
		heap *goheap.GoHeap
		want string // the go_heap value; empty means the key is absent
	}{
		{"unknown", nil, ""},
		{
			"a GC in the interval",
			&goheap.GoHeap{GCCyclesTotal: 3, LiveHeapMaxBytes: &live, MemoryLimitBytes: 9223372036854775807, GCPercent: 100},
			`{"gc_cycles_total":3,"live_heap_max_bytes":52428800,"memory_limit_bytes":9223372036854775807,"gc_percent":100}`,
		},
		{
			"no GC in the interval",
			&goheap.GoHeap{GCCyclesTotal: 3, MemoryLimitBytes: 1 << 30, GCPercent: -1},
			`{"gc_cycles_total":3,"memory_limit_bytes":1073741824,"gc_percent":-1}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := json.Marshal(RuntimeProcessMetric{Runtime: runtimeNameGo, GoHeap: tc.heap})
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(b, &fields))
			got, ok := fields["go_heap"]
			if tc.want == "" {
				assert.False(t, ok)
				return
			}
			assert.JSONEq(t, tc.want, string(got))
		})
	}
}

// Attaching to a new executable can take a while; the snapshot handlers keep
// reading the cache meanwhile instead of waiting on the cycle.
func TestRuntimeCollector_Collect_RunsTheGoHeapProbeOutsideTheCacheLock(t *testing.T) {
	c, tracker := collectorWithRuntimes(t, []RuntimeProcessMetric{{Runtime: runtimeNameGo, PidHost: 10}}, nil)
	readable := false
	tracker.during = func() {
		if readable = c.mu.TryRLock(); readable {
			c.mu.RUnlock()
		}
	}

	c.Collect(context.Background())

	assert.True(t, readable, "the cache was locked while the probe ran")
}
