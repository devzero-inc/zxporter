package goheap

import (
	"errors"
	"io"
	"maps"
	"os"
	"sync"
	"syscall"
)

// GoHeap is one Go process's heap, as measured by the probe.
type GoHeap struct {
	// GCCyclesTotal counts the GC cycles observed since the probe attached to
	// the process's executable (or since nodemon started). Cumulative, so a
	// reader that polls at another cadence than nodemon still gets the rate.
	GCCyclesTotal uint64 `json:"gc_cycles_total"`
	// LiveHeapMaxBytes is the largest live heap a GC cycle marked during the
	// last collection interval, nil when no cycle ran in that interval.
	LiveHeapMaxBytes *uint64 `json:"live_heap_max_bytes,omitempty"`
	// MemoryLimitBytes is the effective GOMEMLIMIT at the last cycle, however
	// it was set; math.MaxInt64 means no limit.
	MemoryLimitBytes int64 `json:"memory_limit_bytes"`
	// GCPercent is the effective GOGC at the last cycle; negative means off.
	GCPercent int32 `json:"gc_percent"`
}

// Process is a Go process the caller wants measured.
type Process struct {
	Pid int
	// Exe is the path to the process's executable as seen from nodemon,
	// normally /proc/<pid>/exe.
	Exe string
}

// rawStats is one process's record in a drained BPF map.
type rawStats struct {
	GCCycles     uint64
	MaxLiveBytes uint64
	MemoryLimit  int64
	GCPercent    int32
}

// kernel is the BPF side, faked in tests.
type kernel interface {
	// attach places the probe on the executable at path.
	attach(path string, t Target) (io.Closer, error)
	// drain returns, and clears, what the probe recorded since the last drain.
	drain() (map[uint32]rawStats, error)
	Close() error
}

// binaryKey identifies an executable file. Two containers started from one
// image see the same file through different overlay mounts, so st_dev differs
// while the kernel places one uprobe on the shared underlying inode: attaching
// twice would count every GC twice. Overlay reports the underlying file's
// inode number, size and mtime, so those identify it across mounts.
type binaryKey struct {
	ino   uint64
	size  int64
	mtime int64
}

type exeState struct {
	link io.Closer // nil when the binary is not probed
	err  error     // why it is not probed
	pids map[int]struct{}
}

type procState struct {
	key      binaryKey
	seen     bool // a GC cycle was observed, so the values below are real
	total    uint64
	limit    int64
	gcPct    int32
	interval *uint64
}

// Stats are cumulative counters for nodemon's own metrics and logs.
type Stats struct {
	Attached int // executables currently probed
	// Skipped counts executables not probed, by reason (one count per
	// executable seen, not per cycle).
	Skipped map[string]int
	// DrainErrors counts collection cycles whose BPF map read failed.
	DrainErrors int
	// LastSkipError is the most recent reason an executable was not probed,
	// with the error text, so a fleet-wide skip can be diagnosed from the log.
	LastSkipError string
}

// Tracker attaches the probe to the executables of the Go processes nodemon
// reports and turns the BPF maps into per-process GoHeap values. It is not
// safe for concurrent Update calls.
type Tracker struct {
	k       kernel
	resolve func(path string) (Target, error)
	stat    func(path string) (binaryKey, error)

	binaries map[binaryKey]*exeState
	procs    map[int]*procState

	mu    sync.Mutex
	stats Stats
}

func newTracker(k kernel, resolve func(string) (Target, error)) *Tracker {
	return &Tracker{
		k:        k,
		resolve:  resolve,
		stat:     statBinary,
		binaries: map[binaryKey]*exeState{},
		procs:    map[int]*procState{},
		stats:    Stats{Skipped: map[string]int{}},
	}
}

func statBinary(path string) (binaryKey, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return binaryKey{}, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return binaryKey{}, errors.New("no stat_t")
	}
	return binaryKey{ino: st.Ino, size: fi.Size(), mtime: fi.ModTime().UnixNano()}, nil
}

// Update drains what the probe recorded since the previous call, attaches to
// executables not seen before and returns the heap of every process in procs
// that has completed at least one GC cycle under the probe.
//
// complete says procs is every Go process nodemon tracks. Only then are
// processes missing from it forgotten and executables nobody runs detached;
// a cycle cut short by its deadline must not drop the rest.
func (t *Tracker) Update(procs []Process, complete bool) map[int]GoHeap {
	// Drain first: it closes the interval. The records are applied after the
	// processes are registered, so a process that joins an executable already
	// probed for another container keeps its first interval.
	drained, err := t.k.drain()
	if err != nil {
		t.mu.Lock()
		t.stats.DrainErrors++
		t.mu.Unlock()
	}
	current := make(map[int]struct{}, len(procs))
	for _, p := range procs {
		current[p.Pid] = struct{}{}
		key, err := t.stat(p.Exe)
		if err != nil {
			continue
		}
		if ps, ok := t.procs[p.Pid]; ok {
			if ps.key == key {
				continue
			}
			// The pid now runs another executable (exec or pid reuse).
			t.forget(p.Pid)
		}
		t.procs[p.Pid] = &procState{key: key}
		b, ok := t.binaries[key]
		if !ok {
			b = &exeState{pids: map[int]struct{}{}}
			b.link, b.err = t.attach(p.Exe)
			t.binaries[key] = b
		}
		b.pids[p.Pid] = struct{}{}
	}

	for _, ps := range t.procs {
		ps.interval = nil
	}
	for pid, raw := range drained {
		ps, ok := t.procs[int(pid)]
		if !ok || raw.GCCycles == 0 {
			continue
		}
		ps.seen = true
		ps.total += raw.GCCycles
		ps.limit = raw.MemoryLimit
		ps.gcPct = raw.GCPercent
		live := raw.MaxLiveBytes
		ps.interval = &live
	}

	if complete {
		for pid := range t.procs {
			if _, ok := current[pid]; !ok {
				t.forget(pid)
			}
		}
	}

	out := make(map[int]GoHeap, len(procs))
	for _, p := range procs {
		ps, ok := t.procs[p.Pid]
		if !ok || !ps.seen || t.binaries[ps.key].link == nil {
			continue
		}
		out[p.Pid] = GoHeap{
			GCCyclesTotal:    ps.total,
			LiveHeapMaxBytes: ps.interval,
			MemoryLimitBytes: ps.limit,
			GCPercent:        ps.gcPct,
		}
	}
	return out
}

func (t *Tracker) attach(exe string) (io.Closer, error) {
	target, err := t.resolve(exe)
	if err == nil {
		var l io.Closer
		if l, err = t.k.attach(exe, target); err == nil {
			t.mu.Lock()
			t.stats.Attached++
			t.mu.Unlock()
			return l, nil
		}
		err = errors.Join(errAttach, err)
	}
	t.mu.Lock()
	t.stats.Skipped[Reason(err)]++
	t.stats.LastSkipError = err.Error()
	t.mu.Unlock()
	return nil, err
}

// forget drops a process and detaches its executable once no tracked process
// runs it. A detached executable that starts again is resolved again.
func (t *Tracker) forget(pid int) {
	ps, ok := t.procs[pid]
	if !ok {
		return
	}
	delete(t.procs, pid)
	b := t.binaries[ps.key]
	delete(b.pids, pid)
	if len(b.pids) > 0 {
		return
	}
	delete(t.binaries, ps.key)
	if b.link != nil {
		// Closing a uprobe link only fails on an already-closed fd.
		_ = b.link.Close()
		t.mu.Lock()
		t.stats.Attached--
		t.mu.Unlock()
	}
}

// Stats returns a copy of the counters.
func (t *Tracker) Stats() Stats {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.stats
	s.Skipped = maps.Clone(t.stats.Skipped)
	return s
}

// Close detaches every probe and releases the BPF objects.
func (t *Tracker) Close() error {
	for key, b := range t.binaries {
		if b.link != nil {
			_ = b.link.Close()
		}
		delete(t.binaries, key)
	}
	t.procs = map[int]*procState{}
	return t.k.Close()
}

var errAttach = errors.New("attach failed")

// Reason names why an executable is not probed, for counters.
func Reason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrNotGo):
		return "not_go"
	case errors.Is(err, ErrUnknownVersion):
		return "unknown_version"
	case errors.Is(err, ErrArch):
		return "arch"
	case errors.Is(err, ErrSymbolNotFound):
		return "symbol_not_found"
	case errors.Is(err, ErrLayout):
		return "layout"
	case errors.Is(err, errAttach):
		return "attach"
	default:
		return "open"
	}
}
