package goheap

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
)

// GoHeap is one Go process's heap, as measured by the probe.
type GoHeap struct {
	// StartTime is the process's start time in clock ticks since boot (field
	// 22 of /proc/<pid>/stat). With the pid it tells a process from a later
	// one that reuses the pid, for a reader that keeps counts across scrapes.
	StartTime uint64 `json:"start_time,omitempty"`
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
	// attach places the probe on the executable at path, which names an
	// executable the caller holds open (exeFile.path).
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

// exeFile is a process's executable, opened once per cycle. Update identifies,
// resolves and attaches through this one open file, so all three see the same
// inode even when the process execs another program in between: resolving one
// file and attaching to another would place the uprobe at an offset computed
// for a different binary, inside an arbitrary instruction.
type exeFile interface {
	io.ReaderAt
	io.Closer
	key() (binaryKey, error)
	// path names the open file for the kernel (/proc/self/fd/<n>), which
	// resolves it to the inode this handle holds, not to whatever the
	// process's /proc/<pid>/exe points at by then.
	path() string
}

type osExe struct{ f *os.File }

func openExe(path string) (exeFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return osExe{f}, nil
}

func (e osExe) ReadAt(b []byte, off int64) (int, error) { return e.f.ReadAt(b, off) }
func (e osExe) Close() error                            { return e.f.Close() }
func (e osExe) path() string                            { return "/proc/self/fd/" + strconv.FormatUint(uint64(e.f.Fd()), 10) }

func (e osExe) key() (binaryKey, error) {
	fi, err := e.f.Stat()
	if err != nil {
		return binaryKey{}, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return binaryKey{}, errors.New("no stat_t")
	}
	return binaryKey{ino: st.Ino, size: fi.Size(), mtime: fi.ModTime().UnixNano()}, nil
}

// procStartTime is the process's start time in clock ticks since boot, field
// 22 of /proc/<pid>/stat, read next to its exe link. With the pid it
// identifies one process: a pid reused between two cycles, even by the same
// executable, has another start time.
func procStartTime(exe string) (uint64, error) {
	b, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "stat"))
	if err != nil {
		return 0, err
	}
	// comm, field 2, is parenthesised and may hold spaces or parentheses:
	// the fields after it start after the last ')'.
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return 0, errors.New("malformed stat")
	}
	fields := bytes.Fields(b[i+1:])
	const startField = 22 - 3 // fields[0] is field 3, state
	if len(fields) <= startField {
		return 0, errors.New("malformed stat")
	}
	return strconv.ParseUint(string(fields[startField]), 10, 64)
}

type exeState struct {
	link io.Closer // nil when the binary is not probed
	err  error     // why it is not probed
	pids map[int]struct{}
}

type procState struct {
	key      binaryKey
	start    uint64 // procStartTime
	quiet    int    // drains still to ignore after the process changed (restartQuiet)
	seen     bool   // a GC cycle was observed, so the values below are real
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
	resolve func(r io.ReaderAt) (Target, error)
	open    func(path string) (exeFile, error)
	start   func(exe string) (uint64, error)
	// records is false when the probe's pids cannot be matched to the
	// processes nodemon reports (InHostPIDNamespace): probes still attach,
	// but no record is applied, so none lands on an unrelated process that
	// happens to share the pid number.
	records bool

	binaries map[binaryKey]*exeState
	procs    map[int]*procState

	mu    sync.Mutex
	stats Stats
}

func newTracker(k kernel, resolve func(io.ReaderAt) (Target, error), records bool) *Tracker {
	return &Tracker{
		k:        k,
		resolve:  resolve,
		open:     openExe,
		start:    procStartTime,
		records:  records,
		binaries: map[binaryKey]*exeState{},
		procs:    map[int]*procState{},
		stats:    Stats{Skipped: map[string]int{}},
	}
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
	// verified holds the pids whose process this cycle identified: only they
	// get records and are reported. One that could not be checked (its stat
	// or executable unreadable) may be another process by now.
	verified := make(map[int]struct{}, len(procs))
	for _, p := range procs {
		current[p.Pid] = struct{}{}
		if t.register(p) {
			verified[p.Pid] = struct{}{}
		}
	}

	for _, ps := range t.procs {
		ps.interval = nil
	}
	for pid, raw := range drained {
		if !t.records {
			break
		}
		ps, ok := t.procs[int(pid)]
		if _, checked := verified[int(pid)]; !ok || !checked || ps.quiet > 0 || raw.GCCycles == 0 {
			continue
		}
		ps.seen = true
		ps.total += raw.GCCycles
		ps.limit = raw.MemoryLimit
		ps.gcPct = raw.GCPercent
		live := raw.MaxLiveBytes
		ps.interval = &live
	}

	for _, ps := range t.procs {
		if ps.quiet > 0 {
			ps.quiet--
		}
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
		if _, checked := verified[p.Pid]; !ok || !checked || !ps.seen || t.binaries[ps.key].link == nil {
			continue
		}
		out[p.Pid] = GoHeap{
			StartTime:        ps.start,
			GCCyclesTotal:    ps.total,
			LiveHeapMaxBytes: ps.interval,
			MemoryLimitBytes: ps.limit,
			GCPercent:        ps.gcPct,
		}
	}
	return out
}

// restartQuiet is how many drains a pid whose process changed gets no record
// from: the one closing the interval it changed in, which mixes both
// programs' cycles, and the next, which can still hold a cycle the old
// program ran just after the previous drain flipped the maps.
const restartQuiet = 2

// register records p under the process and executable it runs now, attaching
// to an executable not seen before, and reports whether p was identified. A
// pid whose executable or start time changed is a new process: its old state
// is dropped and its records are ignored for restartQuiet drains.
func (t *Tracker) register(p Process) bool {
	start, err := t.start(p.Exe)
	if err != nil {
		return false // exited
	}
	f, err := t.open(p.Exe)
	if err != nil {
		return false // exited
	}
	defer func() { _ = f.Close() }()
	key, err := f.key()
	if err != nil {
		return false
	}
	ps, tracked := t.procs[p.Pid]
	switch {
	case tracked && ps.key == key && ps.start == start:
		return true
	case tracked && ps.key == key:
		// The pid reused by another process of the same executable: the
		// probe on it stays, only the process's state starts over.
		t.procs[p.Pid] = &procState{key: key, start: start, quiet: restartQuiet}
		return true
	case tracked:
		t.forget(p.Pid) // exec, or the pid reused by another program
	}
	b, ok := t.binaries[key]
	if !ok {
		b = &exeState{pids: map[int]struct{}{}}
		b.link, b.err = t.attach(f)
		if b.link == nil && transient(b.err) {
			// Not the executable's fault: the next cycle tries again
			// rather than leaving it unprobed for every process running it.
			return false
		}
		t.binaries[key] = b
	}
	ps = &procState{key: key, start: start}
	if tracked {
		ps.quiet = restartQuiet
	}
	t.procs[p.Pid] = ps
	b.pids[p.Pid] = struct{}{}
	return true
}

// transient reports whether an attach failure came from the file or process
// going away rather than from the executable itself.
func transient(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

func (t *Tracker) attach(f exeFile) (io.Closer, error) {
	target, err := t.resolve(f)
	if err == nil {
		var l io.Closer
		if l, err = t.k.attach(f.path(), target); err == nil {
			t.mu.Lock()
			t.stats.Attached++
			t.mu.Unlock()
			return l, nil
		}
		err = errors.Join(errAttach, err)
	}
	t.mu.Lock()
	if !transient(err) {
		t.stats.Skipped[Reason(err)]++
	}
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

// MatchesRecords reports whether the probe's records are matched to processes.
// The probe keys them by pid in the host's initial pid namespace; when
// nodemon runs in another one (a kind or k3d node is a container), those
// numbers name other processes, or none, so Update reports no heap at all.
func (t *Tracker) MatchesRecords() bool { return t.records }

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
