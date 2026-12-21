//go:build linux && (amd64 || arm64)

package goheap

import (
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"
)

const progName = "go_reset_live"

// drainSettle is how long drain waits after flipping the active map before
// it reads the other one, so a probe that read the old index just before the
// flip finishes its update first. A probe run takes microseconds.
const drainSettle = 5 * time.Millisecond

// New loads the BPF maps and returns a Tracker. It fails without the
// privileges to load BPF programs (CAP_BPF and CAP_PERFMON, kernel 5.8+) or on
// a kernel without what the program uses (bpf_probe_read_user, 5.5+); callers
// treat that as "Go heap unavailable" and carry on. Attaching the uprobe needs
// CAP_SYS_ADMIN as well: measured on kernels 6.8 (arm64) and 7.1 (x86-64), the
// perf_uprobe event is refused with EACCES under BPF and PERFMON alone, whatever
// the seccomp or AppArmor profile. Without it every executable is skipped as
// "attach" and Stats.LastSkipError carries the kernel's answer.
//
// Outside the host's initial pid namespace (kind, k3d) the probes attach but
// their records are not used: see MatchesRecords.
func New() (*Tracker, error) {
	// A no-op on kernels that account BPF memory to the cgroup (5.11+); on
	// older ones it needs CAP_SYS_RESOURCE.
	if err := rlimit.RemoveMemlock(); err != nil {
		return nil, fmt.Errorf("removing memlock rlimit: %w", err)
	}
	k, err := newBPFKernel()
	if err != nil {
		return nil, err
	}
	machine := map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64}[runtime.GOARCH]
	return newTracker(k, func(r io.ReaderAt) (Target, error) {
		return Resolve(r, machine)
	}, InHostPIDNamespace("/proc")), nil
}

type bpfKernel struct {
	spec   *ebpf.CollectionSpec
	stats  [2]*ebpf.Map
	active *ebpf.Map

	mu    sync.Mutex
	progs map[Offsets]*ebpf.Program
}

func newBPFKernel() (*bpfKernel, error) {
	spec, err := loadGoheap()
	if err != nil {
		return nil, fmt.Errorf("loading BPF spec: %w", err)
	}
	k := &bpfKernel{spec: spec, progs: map[Offsets]*ebpf.Program{}}
	for i, name := range []string{"heap_stats_0", "heap_stats_1"} {
		if k.stats[i], err = ebpf.NewMap(spec.Maps[name]); err != nil {
			_ = k.Close()
			return nil, fmt.Errorf("creating %s: %w", name, err)
		}
	}
	if k.active, err = ebpf.NewMap(spec.Maps["active"]); err != nil {
		_ = k.Close()
		return nil, fmt.Errorf("creating active: %w", err)
	}
	// Load the programs up front (every table entry shares one layout today)
	// so a kernel that rejects them fails New, not every attach.
	for _, o := range offsetsByMinor {
		if _, err := k.program(o); err != nil {
			_ = k.Close()
			return nil, err
		}
	}
	return k, nil
}

// program returns the probe program for one struct layout, loading it on
// first use. Each layout gets its own program with the offsets as constants;
// all of them share the maps.
func (k *bpfKernel) program(o Offsets) (*ebpf.Program, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if p, ok := k.progs[o]; ok {
		return p, nil
	}
	spec := k.spec.Copy()
	if err := spec.Variables["memory_limit_offset"].Set(o.MemoryLimit); err != nil {
		return nil, err
	}
	if err := spec.Variables["gc_percent_offset"].Set(o.GCPercent); err != nil {
		return nil, err
	}
	coll, err := ebpf.NewCollectionWithOptions(spec, ebpf.CollectionOptions{
		MapReplacements: map[string]*ebpf.Map{
			"heap_stats_0": k.stats[0],
			"heap_stats_1": k.stats[1],
			"active":       k.active,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("loading BPF program: %w", err)
	}
	defer coll.Close()
	p := coll.DetachProgram(progName)
	if p == nil {
		return nil, fmt.Errorf("program %s missing from BPF object", progName)
	}
	k.progs[o] = p
	return p, nil
}

func (k *bpfKernel) attach(path string, t Target) (io.Closer, error) {
	prog, err := k.program(t.Offsets)
	if err != nil {
		return nil, err
	}
	ex, err := link.OpenExecutable(path)
	if err != nil {
		return nil, err
	}
	// Address bypasses cilium's ELF symbol lookup, which stripped binaries
	// would fail; the empty symbol is then only a label.
	return ex.Uprobe("", prog, &link.UprobeOptions{Address: t.FileOffset})
}

// drain flips the map the probe writes to, then reads and clears the other.
func (k *bpfKernel) drain() (map[uint32]rawStats, error) {
	var zero, idx uint32
	if err := k.active.Lookup(zero, &idx); err != nil {
		return nil, fmt.Errorf("reading active map index: %w", err)
	}
	if err := k.active.Update(zero, 1-idx, ebpf.UpdateExist); err != nil {
		return nil, fmt.Errorf("flipping active map: %w", err)
	}
	time.Sleep(drainSettle)

	m := k.stats[idx]
	out := map[uint32]rawStats{}
	var (
		pid uint32
		v   goheapHeapStats
	)
	it := m.Iterate()
	for it.Next(&pid, &v) {
		out[pid] = rawStats{GCCycles: v.GcCycles, MaxLiveBytes: v.MaxLiveBytes, MemoryLimit: v.MemoryLimit, GCPercent: v.GcPercent}
	}
	errs := make([]error, 0, 2)
	if err := it.Err(); err != nil {
		errs = append(errs, fmt.Errorf("reading heap stats: %w", err))
	}
	for pid := range out {
		if err := m.Delete(pid); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			errs = append(errs, fmt.Errorf("clearing heap stats: %w", err))
			break
		}
	}
	return out, errors.Join(errs...)
}

func (k *bpfKernel) Close() error {
	errs := make([]error, 0, len(k.progs)+len(k.stats)+1)
	for _, p := range k.progs {
		errs = append(errs, p.Close())
	}
	for _, m := range append(k.stats[:], k.active) {
		if m != nil {
			errs = append(errs, m.Close())
		}
	}
	return errors.Join(errs...)
}
