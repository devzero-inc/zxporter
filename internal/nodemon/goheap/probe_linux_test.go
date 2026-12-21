//go:build linux && (amd64 || arm64)

package goheap

import (
	"bufio"
	"debug/buildinfo"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// churn keeps a 32 MiB live set and runs a GC every 10ms with nothing
// allocating meanwhile, so each cycle marks just the live set. (Under a busy
// allocator the marked heap also holds what was allocated during the mark,
// which runtime/metrics reports the same way.)
const churnSrc = `package main

import (
	"fmt"
	"os"
	"runtime"
	"time"
)

var live [][]byte

func main() {
	for len(live) < 32<<20/4096 {
		live = append(live, make([]byte, 4096))
	}
	fmt.Println("ready", os.Getpid())
	for {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
}
`

// probeBuild is one way of building the churn program the probe must measure.
type probeBuild struct {
	name      string
	toolchain string // GOTOOLCHAIN value; "local" is the test's own Go
	ldflags   string
	buildmode string
	cgo       bool
}

// probeBuilds are the builds TestNew_MeasuresAGoProcessUnderTheProbe runs:
// the test's own toolchain stripped, unstripped, as a stripped PIE and as a
// stripped cgo binary, plus, when GOHEAP_PROBE_TOOLCHAINS lists toolchains
// (CI sets one per minor in the offsets table), a stripped -trimpath build
// and a stripped PIE with each, the way release pipelines ship Go binaries. Those toolchains are
// downloaded by GOTOOLCHAIN, so the list is opt-in.
func probeBuilds() []probeBuild {
	const stripped = "-s -w"
	builds := []probeBuild{
		{name: "local/stripped", toolchain: "local", ldflags: stripped, buildmode: "exe"},
		{name: "local/unstripped", toolchain: "local", buildmode: "exe"},
		{name: "local/pie-stripped", toolchain: "local", ldflags: stripped, buildmode: "pie"},
		{name: "local/cgo-stripped", toolchain: "local", ldflags: stripped, buildmode: "exe", cgo: true},
	}
	for _, tc := range strings.Fields(os.Getenv("GOHEAP_PROBE_TOOLCHAINS")) {
		builds = append(builds,
			probeBuild{name: tc + "/stripped", toolchain: tc, ldflags: stripped, buildmode: "exe"},
			// Before Go 1.24 an internally linked PIE names its pclntab
			// .data.rel.ro.gopclntab.
			probeBuild{name: tc + "/pie-stripped", toolchain: tc, ldflags: stripped, buildmode: "pie"})
	}
	return builds
}

// The real probe on real processes: it needs root with CAP_BPF, CAP_PERFMON
// and CAP_SYS_ADMIN, in the host's pid namespace (docker run --pid=host), and
// skips without root. CI runs it on the amd64 runner in the runtime-metrics
// kind job, with every minor in the offsets table, since the kind node cannot
// (see InHostPIDNamespace).
func TestNew_MeasuresAGoProcessUnderTheProbe(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs Go programs")
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root with CAP_BPF, CAP_PERFMON and CAP_SYS_ADMIN")
	}
	if !InHostPIDNamespace("/proc") {
		t.Skip("needs the host's initial pid namespace: the probe's pids are that namespace's")
	}
	tr, err := New()
	if errors.Is(err, syscall.EPERM) {
		t.Skipf("no BPF privileges: %v", err)
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = tr.Close() })

	for _, b := range probeBuilds() {
		t.Run(b.name, func(t *testing.T) {
			bin := buildChurn(t, b)
			measureChurn(t, tr, bin)
		})
	}
}

func buildChurn(t *testing.T, b probeBuild) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(churnSrc), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module churn\n\ngo 1.21\n"), 0o600))
	bin := filepath.Join(dir, "churn")
	args := []string{"build", "-trimpath", "-buildmode=" + b.buildmode, "-o", bin}
	if b.ldflags != "" {
		args = append(args, "-ldflags="+b.ldflags)
	}
	build := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), append(args, ".")...) //nolint:staticcheck // the test's own go command, which switches to b.toolchain
	build.Dir = dir
	cgo := "0"
	if b.cgo {
		cgo = "1"
	}
	build.Env = append(os.Environ(), "CGO_ENABLED="+cgo, "GOTOOLCHAIN="+b.toolchain, "GOFLAGS=", "GOROOT=")
	out, err := build.CombinedOutput()
	require.NoError(t, err, string(out))

	// GOTOOLCHAIN must really have built it with the toolchain named.
	info, err := buildinfo.ReadFile(bin)
	require.NoError(t, err)
	want := runtime.Version()
	if b.toolchain != "local" {
		want = b.toolchain
	}
	require.Equal(t, want, info.GoVersion)
	return bin
}

// measureChurn runs bin with GOMEMLIMIT and GOGC set, and requires the probe
// to report its GC cycles, its 32 MiB live set and those two settings, then to
// detach once it exits.
func measureChurn(t *testing.T, tr *Tracker, bin string) {
	t.Helper()
	child := exec.Command(bin)
	child.Env = append(os.Environ(), "GOMEMLIMIT=200MiB", "GOGC=77")
	stdout, err := child.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, child.Start())
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(line, "ready"), line)

	pid := child.Process.Pid
	procs := []Process{{Pid: pid, Exe: "/proc/" + strconv.Itoa(pid) + "/exe"}}
	require.Empty(t, tr.Update(procs, true), "first cycle only attaches")
	require.Equal(t, 1, tr.Stats().Attached, "skipped: %v (%s)", tr.Stats().Skipped, tr.Stats().LastSkipError)

	time.Sleep(time.Second)
	heaps := tr.Update(procs, true)
	require.Contains(t, heaps, pid)
	h := heaps[pid]
	assert.Positive(t, h.GCCyclesTotal)
	require.NotNil(t, h.LiveHeapMaxBytes)
	assert.GreaterOrEqual(t, *h.LiveHeapMaxBytes, uint64(32<<20))
	assert.Less(t, *h.LiveHeapMaxBytes, uint64(48<<20))
	assert.Equal(t, int64(200<<20), h.MemoryLimitBytes)
	assert.Equal(t, int32(77), h.GCPercent)

	// The process exits: the probe is detached.
	require.NoError(t, child.Process.Kill())
	_ = child.Wait()
	assert.Empty(t, tr.Update(nil, true))
	assert.Zero(t, tr.Stats().Attached)
}
