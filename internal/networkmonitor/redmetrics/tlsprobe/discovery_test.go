package tlsprobe

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-logr/logr"
)

// Discovery answers one question: which files on this node should a uprobe be
// attached to. The tests drive it against a process tree fabricated on disk, which
// is the whole reason the process filesystem root is a parameter -- the alternative
// is a test that only runs as root, on Linux, on a node that happens to be running
// something built against OpenSSL.

const (
	containerA = "1111111111111111111111111111111111111111111111111111111111111111"
	containerB = "2222222222222222222222222222222222222222222222222222222222222222"
)

// procTree builds a fabricated process filesystem under a temporary directory.
type procTree struct {
	t    *testing.T
	root string
}

func newProcTree(t *testing.T) *procTree {
	t.Helper()
	return &procTree{t: t, root: filepath.Join(t.TempDir(), "proc")}
}

// addProcess writes one process directory: its cgroup, its memory map, and a root
// symlink pointing at the filesystem the process sees.
func (p *procTree) addProcess(pid, containerID string, imageRoot string, mapped ...string) {
	p.t.Helper()

	dir := filepath.Join(p.root, pid)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		p.t.Fatalf("creating %s: %v", dir, err)
	}

	p.write(filepath.Join(dir, "cgroup"),
		"0::/kubepods.slice/kubepods-burstable.slice/cri-containerd-"+containerID+".scope\n")

	var maps strings.Builder
	maps.WriteString("7f0000000000-7f0000021000 r-xp 00000000 00:00 0 \n")
	maps.WriteString("7f0000021000-7f0000022000 rw-p 00000000 00:00 0                          [heap]\n")
	for _, m := range mapped {
		// The same library appears several times with different permissions. Only
		// the executable mapping is a place code lives.
		maps.WriteString("7f1000000000-7f1000200000 r--p 00000000 fd:01 100 " + m + "\n")
		maps.WriteString("7f1000200000-7f1000400000 r-xp 00200000 fd:01 100 " + m + "\n")
	}
	p.write(filepath.Join(dir, "maps"), maps.String())

	if imageRoot != "" {
		if err := os.Symlink(imageRoot, filepath.Join(dir, "root")); err != nil {
			p.t.Fatalf("linking %s root: %v", pid, err)
		}
	}
}

func (p *procTree) write(path, content string) {
	p.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		p.t.Fatalf("creating %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		p.t.Fatalf("writing %s: %v", path, err)
	}
}

// image creates a directory standing in for a container's filesystem.
func (p *procTree) image(name string) string {
	p.t.Helper()
	dir := filepath.Join(filepath.Dir(p.root), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		p.t.Fatalf("creating %s: %v", dir, err)
	}
	return dir
}

func discover(t *testing.T, p *procTree) Discovery {
	t.Helper()
	got, err := NewScanner(p.root, logr.Discard()).Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	return got
}

// TestDiscoverYieldsOneTargetPerLibraryFile is the point of the slice. A uprobe
// attaches to a file, not to a process, so one attachment covers every process
// mapping that file -- including ones that start later. A node running fifty
// replicas of one image has to produce one target, or the attach loop spends fifty
// probes and fifty times the kernel resource on the same code.
func TestDiscoverYieldsOneTargetPerLibraryFile(t *testing.T) {
	p := newProcTree(t)
	image := p.image("image-a")
	writeOpenSSL(t, filepath.Join(image, "usr/lib/libssl.so.3"))

	p.addProcess("11", containerA, image, "/usr/lib/libssl.so.3")
	p.addProcess("12", containerB, image, "/usr/lib/libssl.so.3")

	got := discover(t, p)

	if len(got.Targets) != 1 {
		t.Fatalf("targets = %d, want 1: %+v", len(got.Targets), got.Targets)
	}
	target := got.Targets[0]
	if target.LibraryPath != "/usr/lib/libssl.so.3" {
		t.Errorf("library path = %q, want /usr/lib/libssl.so.3", target.LibraryPath)
	}
	if len(target.Containers) != 2 {
		t.Errorf("containers = %v, want both processes' containers", target.Containers)
	}
	if len(got.Skipped) != 0 {
		t.Errorf("skipped = %+v, want none", got.Skipped)
	}
}

// TestDiscoverYieldsATargetPerDistinctCopy is the other half of that rule. Two
// containers built from different images hold different files even when the library
// version is identical, and each needs its own attachment: a probe on one file says
// nothing about the other.
func TestDiscoverYieldsATargetPerDistinctCopy(t *testing.T) {
	p := newProcTree(t)
	imageA := p.image("image-a")
	imageB := p.image("image-b")
	writeOpenSSL(t, filepath.Join(imageA, "usr/lib/libssl.so.3"))
	writeOpenSSL(t, filepath.Join(imageB, "usr/lib/libssl.so.3"))

	p.addProcess("11", containerA, imageA, "/usr/lib/libssl.so.3")
	p.addProcess("12", containerB, imageB, "/usr/lib/libssl.so.3")

	got := discover(t, p)

	if len(got.Targets) != 2 {
		t.Fatalf("targets = %d, want 2 distinct copies: %+v", len(got.Targets), got.Targets)
	}
	if got.Targets[0].ProcPath == got.Targets[1].ProcPath {
		t.Fatalf("both targets resolve to %q", got.Targets[0].ProcPath)
	}
}

// A process that never loaded a TLS library is the ordinary case on any node, and it
// is not a finding. Reporting it would bury the containers that genuinely could have
// been covered and were not.
func TestDiscoverIgnoresProcessesWithNoTLSLibrary(t *testing.T) {
	p := newProcTree(t)
	image := p.image("image-a")
	writeSharedObject(t, filepath.Join(image, "lib/libc.so.6"), "malloc", "free")
	// A program linked against libssl names its functions and holds none of them.
	writeSharedObject(t, filepath.Join(image, "usr/sbin/nginx"), "main",
		"-SSL_read", "-SSL_write", "-SSL_set_fd", "-SSL_free")

	p.addProcess("11", containerA, image, "/lib/libc.so.6", "/usr/sbin/nginx")

	got := discover(t, p)

	if len(got.Targets) != 0 {
		t.Fatalf("targets = %+v, want none", got.Targets)
	}
	if len(got.Skipped) != 0 {
		t.Fatalf("skipped = %+v, want none: a process with no TLS library is not a finding", got.Skipped)
	}
}

// A library discovery can see but cannot attach to is the case the diagnostic exists
// for. "Why is this container still opaque?" has to be answerable from the agent's
// own output, because the alternative is shelling into a customer's node.
func TestDiscoverReportsALibraryItCannotAttachTo(t *testing.T) {
	tests := []struct {
		name    string
		symbols []string
		want    string
	}{
		{
			// A build that exports the read and write entry points but not the one
			// that binds a session to a socket. Attaching would produce plaintext
			// that could not be attributed to any connection, which is worse than
			// not attaching: it is measurement filed against the wrong container.
			name:    "missing the socket binding entry point",
			symbols: []string{"SSL_read", "SSL_write", "SSL_free"},
			want:    "SSL_set_fd",
		},
		{
			name:    "stripped of its dynamic symbols",
			symbols: nil,
			want:    "SSL_read",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := newProcTree(t)
			image := p.image("image-a")
			writeSharedObject(t, filepath.Join(image, "usr/lib/libssl.so.3"), tc.symbols...)

			p.addProcess("11", containerA, image, "/usr/lib/libssl.so.3")

			got := discover(t, p)

			if len(got.Targets) != 0 {
				t.Fatalf("targets = %+v, want none", got.Targets)
			}
			if len(got.Skipped) != 1 {
				t.Fatalf("skipped = %+v, want the library reported", got.Skipped)
			}
			skip := got.Skipped[0]
			if !strings.Contains(skip.Reason, tc.want) {
				t.Errorf("reason = %q, want it to name %s", skip.Reason, tc.want)
			}
			if len(skip.Containers) != 1 || skip.Containers[0] != containerA {
				t.Errorf("containers = %v, want the container that is now opaque", skip.Containers)
			}
		})
	}
}

// TestDiscoverCountsStrippedBinariesItCouldNotAssess pins the pass's own blind spot.
//
// A stripped binary named nothing in particular cannot be reported as a skipped
// library, because nothing says it is one -- and it cannot be dismissed either, since
// a statically linked BoringSSL inside it would look exactly the same. It is counted,
// so that a container missing from both lists has an explanation in the output rather
// than only on the node.
func TestDiscoverCountsStrippedBinariesItCouldNotAssess(t *testing.T) {
	p := newProcTree(t)
	image := p.image("image-a")
	writeOpenSSL(t, filepath.Join(image, "usr/lib/libssl.so.3"))
	writeSharedObject(t, filepath.Join(image, "usr/bin/app"), "-malloc")
	writeSharedObject(t, filepath.Join(image, "usr/lib/libc.so.6"), "malloc")

	p.addProcess("11", containerA, image, "/usr/lib/libssl.so.3", "/usr/bin/app", "/usr/lib/libc.so.6")

	got := discover(t, p)

	if len(got.Targets) != 1 {
		t.Fatalf("targets = %+v, want the one attachable library", got.Targets)
	}
	if len(got.Skipped) != 0 {
		t.Fatalf("skipped = %+v, want none: a stripped binary is not a library we can name", got.Skipped)
	}
	if got.Stripped != 1 {
		t.Fatalf("stripped = %d, want 1: the program binary, and not the libc that defines symbols",
			got.Stripped)
	}
	if summary := got.Summary(); !strings.Contains(summary, "define no symbols") {
		t.Errorf("summary = %q, want the unassessable files reported in it", summary)
	}
}

// The process tree is read while it changes underneath. A process exiting between
// the directory listing and the read of its map file is normal, not an error, and
// one unreadable process must not cost the node every other attachment.
func TestDiscoverSkipsMalformedProcessEntries(t *testing.T) {
	p := newProcTree(t)
	image := p.image("image-a")
	writeOpenSSL(t, filepath.Join(image, "usr/lib/libssl.so.3"))

	p.addProcess("11", containerA, image, "/usr/lib/libssl.so.3")

	// A process with no cgroup file: not a container on this node, or already gone.
	if err := os.MkdirAll(filepath.Join(p.root, "12"), 0o755); err != nil {
		t.Fatalf("creating pid 12: %v", err)
	}
	// A process on the host rather than in a container.
	p.write(filepath.Join(p.root, "13", "cgroup"), "0::/system.slice/sshd.service\n")
	p.write(filepath.Join(p.root, "13", "maps"), "7f1000200000-7f1000400000 r-xp 0 fd:01 1 /usr/lib/libssl.so.3\n")
	// Not a process at all.
	p.write(filepath.Join(p.root, "self", "cgroup"), "junk\n")
	p.write(filepath.Join(p.root, "cmdline"), "not a directory\n")
	// A container process whose map file is unparseable.
	p.write(filepath.Join(p.root, "14", "cgroup"),
		"0::/kubepods.slice/cri-containerd-"+containerB+".scope\n")
	p.write(filepath.Join(p.root, "14", "maps"), "\x00\x00 garbage\nnot a mapping line at all\n")
	// A container process mapping a library that is not there to read.
	p.addProcess("15", containerB, p.image("image-empty"), "/usr/lib/libssl.so.3")

	got := discover(t, p)

	if len(got.Targets) != 1 {
		t.Fatalf("targets = %+v, want the one readable library", got.Targets)
	}
	if got.Targets[0].LibraryPath != "/usr/lib/libssl.so.3" {
		t.Errorf("library path = %q", got.Targets[0].LibraryPath)
	}
}

// Discovery runs on every node the DaemonSet lands on, including ones where the
// process filesystem is not mounted where it is expected. That is a node the feature
// cannot cover, not a reason for the agent to fail to start.
func TestDiscoverOnAnAbsentProcessFilesystem(t *testing.T) {
	got, err := NewScanner(filepath.Join(t.TempDir(), "nothing-here"), logr.Discard()).Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(got.Targets) != 0 || len(got.Skipped) != 0 {
		t.Fatalf("got %+v, want nothing discovered", got)
	}
}

// The summary is the diagnostic. It is asserted on because a log line nobody can
// read is the same as no log line: it has to name the file, and the containers that
// depend on it, in terms an operator can match against a pod.
func TestDiscoverySummaryNamesTheFileAndItsContainers(t *testing.T) {
	p := newProcTree(t)
	image := p.image("image-a")
	writeOpenSSL(t, filepath.Join(image, "usr/lib/libssl.so.3"))
	writeSharedObject(t, filepath.Join(image, "usr/lib/libssl.so.1.1"), "SSL_read", "SSL_write")

	p.addProcess("11", containerA, image, "/usr/lib/libssl.so.3")
	p.addProcess("12", containerB, image, "/usr/lib/libssl.so.1.1")

	summary := discover(t, p).Summary()

	for _, want := range []string{
		"/usr/lib/libssl.so.3",
		"/usr/lib/libssl.so.1.1",
		containerA[:12],
		containerB[:12],
		"SSL_set_fd",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary does not mention %q:\n%s", want, summary)
		}
	}
}

// TestScanRemembersWhatEachFileWas pins the cost of a pass. Every container maps a
// libc and its own program, and deciding what a file is means reading its symbols, so
// forgetting the ones already rejected would repeat that for every process, every
// minute. The files are made unreadable after the first pass: a second one that still
// gives the same answer did not read them.
func TestScanRemembersWhatEachFileWas(t *testing.T) {
	p := newProcTree(t)
	image := p.image("shared")
	ssl := filepath.Join(image, "usr/lib/libssl.so.3")
	writeOpenSSL(t, ssl)
	p.addProcess("11", containerA, image, "/usr/lib/libssl.so.3")

	scanner := NewScanner(p.root, logr.Discard())
	first, err := scanner.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if err := os.Chmod(ssl, 0); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	p.addProcess("12", containerB, image, "/usr/lib/libssl.so.3")

	second, err := scanner.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(second.Targets) != 1 || len(second.Skipped) != 0 {
		t.Fatalf("second pass = %+v, want the one target", second)
	}
	if second.Targets[0].ID != first.Targets[0].ID {
		t.Errorf("ID changed from %+v to %+v", first.Targets[0].ID, second.Targets[0].ID)
	}
	if got := second.Targets[0].Containers; len(got) != 2 {
		t.Errorf("containers = %v, want the new one too", got)
	}

	// A library replaced on disk is a different file, and what is known about the old
	// one must not be carried over to it.
	if err := os.Remove(ssl); err != nil {
		t.Fatalf("remove: %v", err)
	}
	writeSharedObject(t, ssl, "SSL_read")
	third, err := scanner.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(third.Targets) != 0 || len(third.Skipped) != 1 {
		t.Fatalf("after replacing the file = %+v, want it skipped", third)
	}
}

// Reading a file through a process that has just exited fails, and says nothing about
// the file: other processes run it too.
func TestScanTriesAgainAfterAFileCouldNotBeRead(t *testing.T) {
	const library = "/usr/lib/libssl.so.3"
	p := newProcTree(t)
	image := p.image("image-a")
	ssl := filepath.Join(image, library)
	writeOpenSSL(t, ssl)
	if err := os.Chmod(ssl, 0); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if f, err := os.Open(ssl); err == nil {
		_ = f.Close()
		t.Skip("running as root, which can read anything")
	}
	p.addProcess("11", containerA, image, library)
	scanner := NewScanner(p.root, logr.Discard())

	first, err := scanner.Scan()
	if err != nil || len(first.Targets) != 0 || len(first.Skipped) != 1 {
		t.Fatalf("while unreadable = %+v, %v; want it skipped", first, err)
	}

	if err := os.Chmod(ssl, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	second, err := scanner.Scan()
	if err != nil || len(second.Targets) != 1 || len(second.Skipped) != 0 {
		t.Fatalf("once readable = %+v, %v; want it a target", second, err)
	}
}

// A process keeps running the library it started with after an upgrade replaces the
// file, and dropping that library would leave its connections in no count at all.
func TestDiscoverFindsALibraryReplacedUnderARunningProcess(t *testing.T) {
	const library = "/usr/lib/libssl.so.3"
	p := newProcTree(t)
	old := filepath.Join(p.image("deleted"), "libssl")
	writeOpenSSL(t, old)
	image := p.image("image-a")
	writeSharedObject(t, filepath.Join(image, library), "SSL_read")
	p.addProcess("11", containerA, image)
	p.write(filepath.Join(p.root, "11", "maps"), "00400000-00600000 r-xp 0 fd:01 100 "+library+" (deleted)\n")
	mapped := filepath.Join(p.root, "11", "map_files", "400000-600000")
	if err := os.MkdirAll(filepath.Dir(mapped), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink(old, mapped); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	got := discover(t, p)

	if len(got.Targets) != 1 || got.Targets[0].LibraryPath != library || got.Targets[0].ProcPath != mapped {
		t.Fatalf("found %+v, want the file still mapped", got)
	}
}

// Offsets are only right for the file they were read from.
func TestTargetOpenRefusesAReplacedFile(t *testing.T) {
	const library = "/usr/lib/libssl.so.3"
	p := newProcTree(t)
	image := p.image("image-a")
	path := filepath.Join(image, library)
	writeOpenSSL(t, path)
	p.addProcess("11", containerA, image, library)
	target := discover(t, p).Targets[0]

	f, err := target.Open()
	if err != nil {
		t.Fatalf("Open before the replacement: %v", err)
	}
	_ = f.Close()

	replacement := path + ".new"
	writeSharedObject(t, replacement, "SSL_read")
	if err := os.Rename(replacement, path); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if f, err := target.Open(); !errors.Is(err, errFileChanged) {
		t.Fatalf("Open after the replacement = %v, %v; want errFileChanged", f, err)
	}
}

func TestFileIDSeparatesDevicesExceptOnAnOverlay(t *testing.T) {
	info := func(device int) os.FileInfo {
		st := &syscall.Stat_t{Ino: 7}
		for range device {
			st.Dev++ // its type differs by platform
		}
		return fakeInfo{sys: st}
	}
	for _, tc := range []struct {
		name      string
		onOverlay bool
		wantSame  bool
	}{
		{"two files when each is on its own disk", false, false},
		{"one file when both mounts are overlays", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := fileIDOf(info(1), tc.onOverlay)
			b, _ := fileIDOf(info(2), tc.onOverlay)
			if (a == b) != tc.wantSame {
				t.Fatalf("%+v and %+v, want same = %v", a, b, tc.wantSame)
			}
		})
	}
}

type fakeInfo struct {
	os.FileInfo
	sys *syscall.Stat_t
}

func (i fakeInfo) Size() int64        { return 1 }
func (i fakeInfo) ModTime() time.Time { return time.Unix(1, 0) }
func (i fakeInfo) Sys() any           { return i.sys }

// A uprobe given the wrong offset lands in the middle of some other instruction, in a
// customer's process.
func TestFindSymbolsGivesEachFunctionsPlaceInTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "libssl.so")
	names := make([]string, 0, 20002)
	// Enough names to span several reads of the string table.
	for i := range 20000 {
		names = append(names, fmt.Sprintf("filler_%05d", i))
	}
	writeSharedObject(t, path, append(names[:200:200], append([]string{"SSL_read"}, append(names[200:], "SSL_write", "-SSL_free")...)...)...)

	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = file.Close() }()

	got, err := findSymbols(file, []string{"SSL_read", "SSL_write", "SSL_free", "SSL_set_fd"})
	if err != nil {
		t.Fatalf("findSymbols: %v", err)
	}
	want := map[string]uint64{"SSL_read": textOffset + 200*16}
	if got.offsets["SSL_read"] != want["SSL_read"] {
		t.Errorf("SSL_read at %#x, want %#x", got.offsets["SSL_read"], want["SSL_read"])
	}
	if _, ok := got.offsets["SSL_free"]; ok {
		t.Error("SSL_free has an offset, and the file only imports it")
	}
}

func TestFindNamesAcrossReads(t *testing.T) {
	for _, pad := range []int{0, 1, symbolBufferBytes - 4, symbolBufferBytes - 1, symbolBufferBytes, 3*symbolBufferBytes - 5} {
		table := strings.Repeat("x", pad) + "SSL_read\x00other\x00"

		got, err := findNames(strings.NewReader(table), []string{"SSL_read", "SSL_read_ex"})

		if err != nil || len(got) != 1 || got[uint32(pad)] != "SSL_read" {
			t.Errorf("after %d bytes: got %v, %v; want SSL_read there", pad, got, err)
		}
	}
}
