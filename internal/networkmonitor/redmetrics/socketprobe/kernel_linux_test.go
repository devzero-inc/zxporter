//go:build amd64 || arm64

package socketprobe

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"

	bpf "github.com/cilium/ebpf"
	"github.com/cilium/ebpf/rlimit"
	"github.com/go-logr/logr/testr"
	"golang.org/x/sys/unix"
)

// TestMain lets this test binary be the init process of a VM, which is how
// hack/bpf-kernel-test.sh runs it on other kernels. The kernel hands BPF_TEST_VM from
// its command line to init.
func TestMain(m *testing.M) {
	if os.Getenv("BPF_TEST_VM") != "init" {
		os.Exit(m.Run())
	}
	for _, fs := range [][2]string{{"proc", "/proc"}, {"sysfs", "/sys"}, {"devtmpfs", "/dev"}} {
		_ = os.MkdirAll(fs[1], 0o755)
		if err := syscall.Mount(fs[0], fs[1], fs[0], 0, ""); err != nil {
			fmt.Printf("mounting %s: %v\n", fs[1], err)
		}
	}
	_ = os.MkdirAll("/tmp", 0o755)

	// A second process, because the eBPF library reads /proc as it starts.
	cmd := exec.Command("/init", "-test.v", "-test.run", "EveryProgram") //nolint:gosec // this binary
	cmd.Env = []string{"BPF_TEST_VM=test", "BPF_TEST_RECEIVE=" + os.Getenv("BPF_TEST_RECEIVE")}
	out, err := cmd.CombinedOutput()
	fmt.Printf("%s\nBPF_TEST_RESULT err=%v\n", out, err)
	// The console sends in the background, and powering off drops what is left: a pass
	// then reads as a failure. TCSBRK with 1 waits until all of it is out (tcdrain).
	if err := unix.IoctlSetInt(int(os.Stdout.Fd()), unix.TCSBRK, 1); err != nil {
		fmt.Printf("draining the console: %v\n", err)
	}
	_ = syscall.Reboot(syscall.LINUX_REBOOT_CMD_POWER_OFF)
}

// Each kernel's verifier decides for itself what it accepts, so this is worth running on
// every kernel the agent supports: hack/bpf-kernel-test.sh does. It needs root, and is
// skipped without it.
func TestEveryProgramLoadsAndTheSocketProgramsAttach(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to load BPF programs")
	}
	if err := rlimit.RemoveMemlock(); err != nil {
		t.Skipf("cannot load BPF programs here: %v", err)
	}
	spec, err := loadSocketprobe()
	if err != nil {
		t.Fatalf("loading the embedded object: %v", err)
	}

	// Loaded on its own, so that this kernel is held to the fallback too. The tracing
	// pair is optional, because kernels before 5.17 cannot load it.
	for name := range spec.Programs {
		if name == "sr_tcp_recvmsg_fentry" || name == "sr_tcp_recvmsg_fexit" {
			continue
		}
		one := spec.Copy()
		for other := range one.Programs {
			if other != name {
				delete(one.Programs, other)
			}
		}
		coll, err := bpf.NewCollection(one)
		if err != nil {
			t.Errorf("program %s: %v", name, err)
			continue
		}
		coll.Close()
	}

	kprobe := &kprobeObjects{}
	if err := spec.Copy().LoadAndAssign(kprobe, nil); err != nil {
		t.Fatalf("loading the fallback: %v", err)
	}
	defer func() { _ = kprobe.Close() }()
	links, err := kprobe.attachRecv()
	if err != nil {
		t.Errorf("attaching the fallback: %v", err)
	}
	for _, l := range links {
		_ = l.Close()
	}

	probe := New(testr.New(t), true)
	if err := probe.Attach(); err != nil {
		t.Fatalf("attaching: %v", err)
	}
	defer func() { _ = probe.Close() }()
	// The fallback works everywhere, so without this a kernel that stopped accepting the
	// tracing pair would still pass, with its limit on receives in flight.
	if want := os.Getenv("BPF_TEST_RECEIVE"); want != "" && probe.objs.describe() != want {
		t.Errorf("receives are measured with %s, want %s on this kernel", probe.objs.describe(), want)
	}
}
