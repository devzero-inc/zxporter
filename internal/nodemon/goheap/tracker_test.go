package goheap

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeKernel records attaches and serves queued drains.
type fakeKernel struct {
	attached map[string]*fakeLink // by path
	attachFn func(path string) error
	drains   []map[uint32]rawStats
	drainErr error
}

type fakeLink struct{ closed bool }

func (l *fakeLink) Close() error { l.closed = true; return nil }

func (k *fakeKernel) attach(path string, _ Target) (io.Closer, error) {
	if k.attachFn != nil {
		if err := k.attachFn(path); err != nil {
			return nil, err
		}
	}
	l := &fakeLink{}
	k.attached[path] = l
	return l, nil
}

func (k *fakeKernel) drain() (map[uint32]rawStats, error) {
	if k.drainErr != nil {
		return nil, k.drainErr
	}
	if len(k.drains) == 0 {
		return nil, nil
	}
	d := k.drains[0]
	k.drains = k.drains[1:]
	return d, nil
}

func (k *fakeKernel) Close() error { return nil }

// fakeExe is an open executable; its path is what the kernel is handed.
type fakeExe struct {
	exe string
	k   binaryKey
}

func (f fakeExe) ReadAt([]byte, int64) (int, error) { return 0, io.EOF }
func (f fakeExe) Close() error                      { return nil }
func (f fakeExe) key() (binaryKey, error)           { return f.k, nil }
func (f fakeExe) path() string                      { return fdPath(f.exe) }

// fdPath is the path the kernel gets for the handle opened on exe.
func fdPath(exe string) string { return "fd:" + exe }

// newTestTracker returns a tracker whose executables are identified by the
// keys map (path -> key) and resolved by resolveErr (path -> error). Every
// process has start time 1 unless tr.start is replaced.
func newTestTracker(keys map[string]binaryKey, resolveErr map[string]error) (*Tracker, *fakeKernel) {
	k := &fakeKernel{attached: map[string]*fakeLink{}}
	tr := newTracker(k, func(r io.ReaderAt) (Target, error) {
		if err := resolveErr[r.(fakeExe).exe]; err != nil {
			return Target{}, err
		}
		return Target{FileOffset: 0x1000, GoVersion: "go1.26.4"}, nil
	}, true)
	tr.open = func(path string) (exeFile, error) {
		key, ok := keys[path]
		if !ok {
			return nil, fs.ErrNotExist
		}
		return fakeExe{exe: path, k: key}, nil
	}
	tr.start = func(string) (uint64, error) { return 1, nil }
	return tr, k
}

func u64(v uint64) *uint64 { return &v }

// Two containers of one image: one probe, both processes measured, the
// interval maximum reset after each read and the rest carried over.
func TestTracker_Update_ReportsEachProcessFromOneProbePerExecutable(t *testing.T) {
	img := binaryKey{ino: 7, size: 100, mtime: 1}
	tr, k := newTestTracker(map[string]binaryKey{"/proc/10/exe": img, "/proc/20/exe": img}, nil)
	procs := []Process{{Pid: 10, Exe: "/proc/10/exe"}, {Pid: 20, Exe: "/proc/20/exe"}}

	// Cycle 1 attaches; nothing has run under the probe yet.
	assert.Empty(t, tr.Update(procs, true))
	require.Len(t, k.attached, 1, "one probe per executable file")

	k.drains = []map[uint32]rawStats{
		{
			10: {GCCycles: 3, MaxLiveBytes: 50 << 20, MemoryLimit: 1 << 30, GCPercent: 100},
			20: {GCCycles: 1, MaxLiveBytes: 8 << 20, MemoryLimit: 1<<63 - 1, GCPercent: -1},
			99: {GCCycles: 5, MaxLiveBytes: 1}, // a process nodemon does not track
		},
		{10: {GCCycles: 2, MaxLiveBytes: 40 << 20, MemoryLimit: 512 << 20, GCPercent: 50}},
		{},
	}
	assert.Equal(t, map[int]GoHeap{
		10: {StartTime: 1, GCCyclesTotal: 3, LiveHeapMaxBytes: u64(50 << 20), MemoryLimitBytes: 1 << 30, GCPercent: 100},
		20: {StartTime: 1, GCCyclesTotal: 1, LiveHeapMaxBytes: u64(8 << 20), MemoryLimitBytes: 1<<63 - 1, GCPercent: -1},
	}, tr.Update(procs, true))

	assert.Equal(t, map[int]GoHeap{
		10: {StartTime: 1, GCCyclesTotal: 5, LiveHeapMaxBytes: u64(40 << 20), MemoryLimitBytes: 512 << 20, GCPercent: 50},
		20: {StartTime: 1, GCCyclesTotal: 1, LiveHeapMaxBytes: nil, MemoryLimitBytes: 1<<63 - 1, GCPercent: -1},
	}, tr.Update(procs, true), "no GC in the interval: no live heap, totals and settings carried over")

	assert.Equal(t, map[int]GoHeap{
		10: {StartTime: 1, GCCyclesTotal: 5, MemoryLimitBytes: 512 << 20, GCPercent: 50},
		20: {StartTime: 1, GCCyclesTotal: 1, MemoryLimitBytes: 1<<63 - 1, GCPercent: -1},
	}, tr.Update(procs, true))
	assert.Equal(t, 1, tr.Stats().Attached)
}

// An executable that cannot be probed reports nothing for its processes,
// counts once per executable and is not retried every cycle.
func TestTracker_Update_CountsAndSkipsExecutablesItCannotProbe(t *testing.T) {
	for _, tc := range []struct {
		name       string
		resolveErr error
		attachErr  error
		reason     string
	}{
		{name: "unknown Go version", resolveErr: ErrUnknownVersion, reason: "unknown_version"},
		{name: "symbol not found", resolveErr: ErrSymbolNotFound, reason: "symbol_not_found"},
		{name: "unexpected layout", resolveErr: ErrLayout, reason: "layout"},
		{name: "attach refused", attachErr: errors.New("operation not permitted"), reason: "attach"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := binaryKey{ino: 1}
			tr, k := newTestTracker(map[string]binaryKey{"/proc/10/exe": key, "/proc/20/exe": key},
				map[string]error{"/proc/10/exe": tc.resolveErr})
			attempts := 0
			k.attachFn = func(string) error { attempts++; return tc.attachErr }
			procs := []Process{{Pid: 10, Exe: "/proc/10/exe"}, {Pid: 20, Exe: "/proc/20/exe"}}

			tr.Update(procs, true)
			// The probe map holds data for the pid (another nodemon's probe,
			// or a stale entry): still nothing is reported.
			k.drains = []map[uint32]rawStats{{10: {GCCycles: 1, MaxLiveBytes: 1}}}
			assert.Empty(t, tr.Update(procs, true))

			assert.Equal(t, map[string]int{tc.reason: 1}, tr.Stats().Skipped)
			assert.Zero(t, tr.Stats().Attached)
			assert.LessOrEqual(t, attempts, 1)
		})
	}
}

// Detaching follows the processes: the probe goes when the last process of
// its executable is gone, but not on a cycle whose process list was cut short.
func TestTracker_Update_DetachesWhenTheLastProcessOfAnExecutableExits(t *testing.T) {
	key := binaryKey{ino: 1}
	tr, k := newTestTracker(map[string]binaryKey{"/proc/10/exe": key, "/proc/20/exe": key}, nil)
	both := []Process{{Pid: 10, Exe: "/proc/10/exe"}, {Pid: 20, Exe: "/proc/20/exe"}}
	tr.Update(both, true)
	link := k.attached[fdPath("/proc/10/exe")]
	require.NotNil(t, link)

	tr.Update(nil, false)
	assert.False(t, link.closed, "an incomplete cycle forgets nobody")

	tr.Update(both[1:], true)
	assert.False(t, link.closed, "pid 20 still runs the executable")

	tr.Update(nil, true)
	assert.True(t, link.closed)
	assert.Zero(t, tr.Stats().Attached)

	// It starts again: resolved and attached again.
	tr.Update(both[:1], true)
	require.Len(t, k.attached, 1)
	assert.False(t, k.attached[fdPath("/proc/10/exe")].closed)
}

// A pid that now runs another executable (exec, or pid reuse) starts over:
// its old totals and settings belong to the old program.
func TestTracker_Update_StartsOverWhenAPidRunsAnotherExecutable(t *testing.T) {
	keys := map[string]binaryKey{"/proc/10/exe": {ino: 1}}
	tr, k := newTestTracker(keys, nil)
	procs := []Process{{Pid: 10, Exe: "/proc/10/exe"}}
	tr.Update(procs, true)
	k.drains = []map[uint32]rawStats{{10: {GCCycles: 4, MaxLiveBytes: 9, MemoryLimit: 5, GCPercent: 100}}}
	require.Contains(t, tr.Update(procs, true), 10)
	first := k.attached[fdPath("/proc/10/exe")]

	keys["/proc/10/exe"] = binaryKey{ino: 2}
	// The drain closing this interval holds cycles of both programs.
	k.drains = []map[uint32]rawStats{{10: {GCCycles: 1, MaxLiveBytes: 7, MemoryLimit: 3, GCPercent: 50}}}
	assert.Empty(t, tr.Update(procs, true), "nothing known about the new program yet")
	assert.True(t, first.closed, "the old executable has no process left")

	// The next drain can still hold a cycle the old program ran right after
	// the previous drain flipped the maps.
	k.drains = []map[uint32]rawStats{
		{10: {GCCycles: 1, MaxLiveBytes: 6, MemoryLimit: 3, GCPercent: 50}},
		{10: {GCCycles: 2, MaxLiveBytes: 8, MemoryLimit: 3, GCPercent: 50}},
	}
	assert.Empty(t, tr.Update(procs, true))
	assert.Equal(t, map[int]GoHeap{10: {StartTime: 1, GCCyclesTotal: 2, LiveHeapMaxBytes: u64(8), MemoryLimitBytes: 3, GCPercent: 50}},
		tr.Update(procs, true), "counted from the new program's first full interval")
}

// A pid reused by another process of the same executable starts over too:
// the start time tells the two apart.
func TestTracker_Update_StartsOverWhenAPidIsReusedByTheSameExecutable(t *testing.T) {
	tr, k := newTestTracker(map[string]binaryKey{"/proc/10/exe": {ino: 1}}, nil)
	procs := []Process{{Pid: 10, Exe: "/proc/10/exe"}}
	tr.Update(procs, true)
	k.drains = []map[uint32]rawStats{{10: {GCCycles: 4, MaxLiveBytes: 9, MemoryLimit: 5, GCPercent: 100}}}
	require.Contains(t, tr.Update(procs, true), 10)

	link := k.attached[fdPath("/proc/10/exe")]

	tr.start = func(string) (uint64, error) { return 2, nil }
	k.drains = []map[uint32]rawStats{
		{10: {GCCycles: 1, MaxLiveBytes: 7, MemoryLimit: 5, GCPercent: 100}},
		{10: {GCCycles: 1, MaxLiveBytes: 7, MemoryLimit: 5, GCPercent: 100}},
		{10: {GCCycles: 3, MaxLiveBytes: 6, MemoryLimit: 5, GCPercent: 100}},
	}
	assert.Empty(t, tr.Update(procs, true), "the old process's totals and settings are gone")
	assert.Empty(t, tr.Update(procs, true))
	assert.Equal(t, map[int]GoHeap{10: {StartTime: 2, GCCyclesTotal: 3, LiveHeapMaxBytes: u64(6), MemoryLimitBytes: 5, GCPercent: 100}},
		tr.Update(procs, true))
	assert.False(t, link.closed, "the probe is kept, not detached and attached again")
	assert.Len(t, k.attached, 1)
	assert.Equal(t, 1, tr.Stats().Attached)
}

// A tracked process this cycle could not identify (its stat or executable
// unreadable) may be another process already: nothing is reported for it.
func TestTracker_Update_ReportsNothingForAProcessItCouldNotIdentify(t *testing.T) {
	tr, k := newTestTracker(map[string]binaryKey{"/proc/10/exe": {ino: 1}}, nil)
	procs := []Process{{Pid: 10, Exe: "/proc/10/exe"}}
	tr.Update(procs, true)
	k.drains = []map[uint32]rawStats{{10: {GCCycles: 4, MaxLiveBytes: 9, MemoryLimit: 5, GCPercent: 100}}}
	require.Contains(t, tr.Update(procs, true), 10)

	tr.start = func(string) (uint64, error) { return 0, fs.ErrNotExist }
	k.drains = []map[uint32]rawStats{{10: {GCCycles: 1, MaxLiveBytes: 7, MemoryLimit: 5, GCPercent: 100}}}
	assert.Empty(t, tr.Update(procs, true))
}

// Outside the host's pid namespace the probe's pids name other processes:
// it still attaches, and reports nothing.
func TestTracker_Update_ReportsNothingWhenRecordsCannotBeMatched(t *testing.T) {
	tr, k := newTestTracker(map[string]binaryKey{"/proc/10/exe": {ino: 1}}, nil)
	tr.records = false
	procs := []Process{{Pid: 10, Exe: "/proc/10/exe"}}
	tr.Update(procs, true)
	k.drains = []map[uint32]rawStats{{10: {GCCycles: 4, MaxLiveBytes: 9, MemoryLimit: 5, GCPercent: 100}}}
	assert.Empty(t, tr.Update(procs, true))
	assert.Equal(t, 1, tr.Stats().Attached)
}

// A process that exits while its executable is attached is not the
// executable's fault: the next cycle retries for the processes still running it.
func TestTracker_Update_RetriesAnAttachThatFailedBecauseTheProcessExited(t *testing.T) {
	key := binaryKey{ino: 1}
	tr, k := newTestTracker(map[string]binaryKey{"/proc/10/exe": key, "/proc/20/exe": key}, nil)
	k.attachFn = func(string) error { return fs.ErrNotExist }
	tr.Update([]Process{{Pid: 10, Exe: "/proc/10/exe"}}, true)
	assert.Zero(t, tr.Stats().Attached)

	k.attachFn = nil
	tr.Update([]Process{{Pid: 20, Exe: "/proc/20/exe"}}, true)
	assert.Equal(t, 1, tr.Stats().Attached)
	assert.Empty(t, tr.Stats().Skipped)
}

// A failed map read loses that interval, is counted, and keeps the totals.
func TestTracker_Update_CountsADrainFailure(t *testing.T) {
	tr, k := newTestTracker(map[string]binaryKey{"/proc/10/exe": {ino: 1}}, nil)
	procs := []Process{{Pid: 10, Exe: "/proc/10/exe"}}
	tr.Update(procs, true)
	k.drains = []map[uint32]rawStats{{10: {GCCycles: 2, MaxLiveBytes: 9, MemoryLimit: 5, GCPercent: 100}}}
	tr.Update(procs, true)

	k.drainErr = errors.New("map read failed")
	assert.Equal(t, map[int]GoHeap{10: {StartTime: 1, GCCyclesTotal: 2, MemoryLimitBytes: 5, GCPercent: 100}}, tr.Update(procs, true))
	assert.Equal(t, 1, tr.Stats().DrainErrors)
}

func TestProcStartTime_ReadsField22AfterTheCommand(t *testing.T) {
	for _, tc := range []struct {
		name, stat string
		want       uint64
		wantErr    bool
	}{
		{name: "plain", stat: "42 (caddy) S 1 42 42 0 -1 4194560 100 0 0 0 5 3 0 0 20 0 9 0 123456 1 2 3", want: 123456},
		{name: "command with spaces and parentheses", stat: "42 (a) b (c)) S 1 42 42 0 -1 4194560 100 0 0 0 5 3 0 0 20 0 9 0 777 1", want: 777},
		{name: "truncated", stat: "42 (caddy) S 1 42", wantErr: true},
		{name: "no command", stat: "42 caddy S", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "stat"), []byte(tc.stat+"\n"), 0o600))
			got, err := procStartTime(filepath.Join(dir, "exe"))
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
