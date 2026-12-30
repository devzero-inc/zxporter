// Package tlsprobe finds the TLS libraries running on a node. Package socketprobe
// attaches to what it finds.
//
// A connection carrying TLS is opaque to the socket probes: they read the same
// stream the wire carries, which is ciphertext, so no request boundary is visible in
// it and the connection can only be counted, never measured. The way past that is to
// read the plaintext where the application hands it to its TLS library, one layer
// above the socket. This package answers the first question that requires: which
// files on this node hold that library.
//
// Discovery is deliberately a pure read of a process filesystem tree. It takes the
// root as a parameter so it can run against a fabricated tree in a test, with no
// root, no kernel and no eBPF -- the decisions it makes about which library is worth
// attaching to are the part most likely to be wrong, and they are worth testing on
// every platform rather than only on a node.
package tlsprobe

import (
	"bufio"
	"debug/elf"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/go-logr/logr"
)

// requiredSymbols are the entry points a library has to export before a uprobe on it
// can produce an attributable measurement.
//
// SSL_read and SSL_write are where the plaintext is. SSL_free is where the session
// ends, and without it the map keyed by session address grows for the life of the
// process. SSL_set_fd is the one that looks optional and is not: it is the only place
// the session is tied to a socket, and plaintext that cannot be tied to a socket
// cannot be attributed to a container. Measurement filed against the wrong container
// is worse than no measurement, so a library missing it is left alone.
var requiredSymbols = []string{"SSL_read", "SSL_write", "SSL_set_fd", "SSL_free"}

// optionalSymbols are attached to where they exist. OpenSSL gained them in 1.1.1 and
// BoringSSL has neither; CPython calls nothing else.
var optionalSymbols = []string{"SSL_read_ex", "SSL_write_ex"}

// maxMapEntries bounds the work one process can cost. A process with a pathological
// number of mappings is not a reason for discovery to stall the agent at startup.
const maxMapEntries = 20000

// Target is one file to attach uprobes to.
//
// A uprobe attaches to the file, not to the process, so one attachment covers every
// process mapping that file -- including processes that start afterwards. Containers
// therefore records who is known to depend on this file right now, for the
// diagnostic; it is not the set of processes the probe will cover.
type Target struct {
	// ID identifies the file across passes and across the paths that reach it.
	ID FileID
	// ProcPath reaches the file from the agent, through the process filesystem.
	ProcPath string
	// Offsets is where each function to attach to starts in the file, by name. The
	// functions only some libraries have are absent from it when this one lacks them.
	Offsets map[string]uint64
	// LibraryPath is the path as the processes mapping it see it, which is what an
	// operator will recognise.
	LibraryPath string
	// Containers are the container IDs known to map this file.
	Containers []string
}

// FileID identifies a file by what its image layer gives every container that uses it.
//
// Two containers of one image see the same library through different overlay mounts,
// so the device number differs and os.SameFile says they are two files. The kernel
// attaches a uprobe to the file beneath the overlay, which is one, and a second
// attachment would run the probes twice on every call. The inode number does come
// from the file beneath, and the size and modification time tell apart two files that
// share a number on different filesystems.
//
// They can't tell apart copies of one disk image, so Device is set wherever it means
// something, which is everywhere but on an overlay.
type FileID struct {
	Device  uint64
	Inode   uint64
	Size    int64
	ModTime int64
}

func fileIDOf(info os.FileInfo, onOverlay bool) (FileID, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return FileID{}, false
	}
	id := FileID{Inode: st.Ino, Size: info.Size(), ModTime: info.ModTime().UnixNano()}
	if !onOverlay {
		id.Device = uint64(st.Dev) //nolint:gosec,unconvert // signed and 32 bits wide on some platforms
	}
	return id, true
}

// Open opens the file the target was found to be. It fails if the path now reaches
// another one, whose functions are not where Offsets says.
func (t Target) Open() (*os.File, error) {
	return openFile(t.ProcPath, t.ID)
}

// errFileChanged means a path reaches a different file from the one it did.
var errFileChanged = errors.New("replaced since it was found")

func openFile(path string, want FileID) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if id, ok := fileIDOf(info, isOverlay(path)); !ok || id != want {
		_ = f.Close()
		return nil, errFileChanged
	}
	return f, nil
}

// Skip is a library discovery found but will not attach to, with the reason.
//
// It is a Target that did not qualify, and says so by embedding one: the same file,
// identified the same way, differing only in that something stopped the attachment.
//
// This exists so that "why is this container still opaque?" is answerable from the
// agent's own output. Without it the answer requires shelling into a customer node.
type Skip struct {
	Target
	Reason string
}

// Discovery is everything one pass over the process tree found.
type Discovery struct {
	Targets []Target
	Skipped []Skip
	// Stripped counts files that define no symbols and are not named like a TLS
	// library, so they appear in neither list above.
	//
	// They are counted rather than named because there is nothing to say about any
	// one of them. A stripped binary is exactly as opaque to this pass as every other
	// stripped binary on the node: if a TLS library were statically linked into it,
	// no symbol would say so. Most of them are ordinary programs. Naming them would
	// bury the two lists that mean something; dropping them silently would hide the
	// one blind spot this pass has, which is the question an operator asks when a
	// container they expected to be covered is not in either list.
	Stripped int
}

// Scanner finds TLS libraries, and remembers what each file turned out to be: every
// pass after the first reads only the files it has not seen.
type Scanner struct {
	procRoot string
	log      logr.Logger
	known    map[FileID]assessment
}

// NewScanner builds a Scanner over the process filesystem rooted at procRoot.
func NewScanner(procRoot string, log logr.Logger) *Scanner {
	return &Scanner{procRoot: procRoot, log: log, known: map[FileID]assessment{}}
}

// Scan walks the process filesystem and reports the TLS libraries mapped by
// containers on this node now.
//
// It does not fail the node. A process that exits mid-walk, a mapping that cannot be
// parsed, a library that cannot be read: each costs that one entry and nothing else,
// because the alternative is that a single unreadable process makes the whole feature
// unavailable on the node. An absent procRoot is likewise empty rather than an error
// -- that is a node the feature cannot cover, not a reason for the agent not to run.
func (s *Scanner) Scan() (Discovery, error) {
	dirs, err := os.ReadDir(s.procRoot)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			s.log.V(1).Info("no process filesystem to walk", "procRoot", s.procRoot)
			return Discovery{}, nil
		}
		return Discovery{}, fmt.Errorf("reading %s: %w", s.procRoot, err)
	}

	acc := &accumulator{
		log: s.log, known: s.known, files: map[FileID]*entry{}, unreadable: map[string]*entry{},
	}
	for _, dir := range dirs {
		if !dir.IsDir() || !isPID(dir.Name()) {
			continue
		}
		acc.visitProcess(filepath.Join(s.procRoot, dir.Name()))
	}

	// Only what is still mapped is worth remembering.
	s.known = make(map[FileID]assessment, len(acc.files))
	for id, e := range acc.files {
		s.known[id] = e.assessment
	}
	return acc.result(), nil
}

// candidate is one executable, file-backed mapping seen in one process.
type candidate struct {
	hostPath    string
	libraryPath string
	containerID string
}

// accumulator folds the candidates found across processes into one entry per file.
type accumulator struct {
	log logr.Logger
	// known is what earlier passes concluded.
	known map[FileID]assessment
	files map[FileID]*entry
	// unreadable holds files that could not be read, by path. Usually the process they
	// were reached through has gone, so nothing is concluded about the file: another
	// process mapping it, or the next pass, tries again.
	unreadable map[string]*entry
}

type entry struct {
	assessment
	id          FileID
	hostPath    string
	libraryPath string
	containers  map[string]struct{}
}

// visitProcess reads one process directory. Every failure here is expected often
// enough that none of them is logged above debug: the tree changes while it is read.
func (a *accumulator) visitProcess(pidDir string) {
	containerID, ok := readContainerID(filepath.Join(pidDir, "cgroup"))
	if !ok {
		// Not a container on this node, or gone before it could be read. Host
		// processes are out of scope: these are container RED metrics.
		return
	}

	mapped, err := readMappedFiles(filepath.Join(pidDir, "maps"))
	if err != nil {
		a.log.V(1).Info("skipping process with unreadable memory map", "pidDir", pidDir, "err", err)
		return
	}

	for _, m := range mapped {
		// The library path is what the process sees, which is only meaningful inside
		// its own filesystem. Reaching the same file from the agent goes through the
		// process root link.
		hostPath := filepath.Join(pidDir, "root", m.path)
		if m.deleted {
			// Replaced on disk, and still what this process runs. The path reaches the
			// replacement or nothing; the mapping itself still reaches the file.
			hostPath = filepath.Join(pidDir, "map_files", m.addresses)
		}
		a.consider(candidate{hostPath: hostPath, libraryPath: m.path, containerID: containerID})
	}
}

// consider folds one candidate into the accumulated entries, reading its symbols the
// first time the underlying file is seen.
func (a *accumulator) consider(c candidate) {
	info, statErr := os.Stat(c.hostPath)

	var id FileID
	identified := false
	if statErr == nil {
		id, identified = fileIDOf(info, isOverlay(c.hostPath))
	}

	e := a.unreadable[c.hostPath]
	if identified {
		e = a.files[id]
	}
	if e != nil {
		e.containers[c.containerID] = struct{}{}
		return
	}

	assessed, ok := assessment{}, false
	if identified {
		assessed, ok = a.known[id]
	}
	if !ok {
		var read bool
		assessed, read = assess(c.hostPath, c.libraryPath, id, statErr)
		identified = identified && read
	}

	// A file with nothing to do with TLS is recorded and then left out of the result:
	// reporting it would bury the containers that could have been covered, but
	// forgetting it means reading the same libc once per process on the node.
	e = &entry{
		assessment:  assessed,
		id:          id,
		hostPath:    c.hostPath,
		libraryPath: c.libraryPath,
		containers:  map[string]struct{}{c.containerID: {}},
	}
	if identified {
		a.files[id] = e
	} else {
		a.unreadable[c.hostPath] = e
	}
}

// assessment is what one file turned out to be.
type assessment struct {
	// reason is why the file cannot be attached to, and is empty when it can.
	reason string
	// interesting is whether the file is worth naming in the diagnostic at all.
	//
	// This is what keeps the diagnostic readable. Every executable mapping on the
	// node reaches assess, most of them ordinary libraries and program binaries, and
	// a report listing all of them answers nothing. A file is worth naming when it is
	// named like a TLS library, or when it exports at least one of the symbols we
	// need -- which is how a statically linked BoringSSL inside an application binary
	// gets found despite being named nothing in particular.
	interesting bool
	// stripped is whether the file defines no symbols.
	//
	// It is tracked separately from interesting because a stripped file is the one
	// case where "not interesting" does not mean "has nothing to do with TLS": it
	// means the question could not be asked. See Discovery.Stripped.
	stripped bool
	// offsets is Target.Offsets, for a file that can be attached to.
	offsets map[string]uint64
}

// assess decides what one file is. It reports false when the file could not be read,
// so that what it returned is about this attempt and not about the file.
func assess(hostPath, libraryPath string, id FileID, statErr error) (assessment, bool) {
	named := isTLSLibraryName(filepath.Base(libraryPath))

	if statErr != nil {
		return assessment{
			reason:      fmt.Sprintf("cannot be read from the agent: %v", statErr),
			interesting: named,
		}, false
	}

	var symbols symbolTable
	f, err := openFile(hostPath, id)
	if err == nil {
		symbols, err = findSymbols(f, slices.Concat(requiredSymbols, optionalSymbols))
		_ = f.Close()
	}
	if err != nil {
		var malformed *elf.FormatError
		return assessment{
			reason:      fmt.Sprintf("cannot be read as an object file: %v", err),
			interesting: named,
		}, errors.As(err, &malformed)
	}

	missing := make([]string, 0, len(requiredSymbols))
	found := 0
	for _, want := range requiredSymbols {
		if _, ok := symbols.offsets[want]; ok {
			found++
			continue
		}
		missing = append(missing, want)
	}

	switch {
	case len(missing) == 0:
		return assessment{interesting: true, offsets: symbols.offsets}, true
	case symbols.empty:
		return assessment{
			reason:      "defines no symbols; cannot locate " + strings.Join(missing, ", "),
			interesting: named,
			stripped:    true,
		}, true
	default:
		return assessment{
			reason:      "missing required symbols: " + strings.Join(missing, ", "),
			interesting: named || found > 0,
		}, true
	}
}

// result sorts the accumulated entries into the two lists. The order is stable so
// that the diagnostic reads the same way on two consecutive passes over an unchanged
// node, which is what makes a change in it worth noticing.
func (a *accumulator) result() Discovery {
	var out Discovery
	entries := slices.Collect(maps.Values(a.files))
	for _, e := range a.unreadable {
		if a.files[e.id] == nil {
			// Otherwise the file was read after all, through another process.
			entries = append(entries, e)
		}
	}
	for _, e := range entries {
		if !e.interesting {
			// A stripped file is not named, but it is not forgotten either: it is the
			// one case where being left out of both lists is a limit of the pass
			// rather than a fact about the file.
			if e.stripped {
				out.Stripped++
			}
			continue
		}
		containers := make([]string, 0, len(e.containers))
		for id := range e.containers {
			containers = append(containers, id)
		}
		sort.Strings(containers)

		found := Target{
			ID:          e.id,
			ProcPath:    e.hostPath,
			Offsets:     e.offsets,
			LibraryPath: e.libraryPath,
			Containers:  containers,
		}
		if e.reason == "" {
			out.Targets = append(out.Targets, found)
			continue
		}
		out.Skipped = append(out.Skipped, Skip{Target: found, Reason: e.reason})
	}

	sort.Slice(out.Targets, func(i, j int) bool {
		return lessByFile(out.Targets[i], out.Targets[j])
	})
	sort.Slice(out.Skipped, func(i, j int) bool {
		return lessByFile(out.Skipped[i].Target, out.Skipped[j].Target)
	})
	return out
}

// lessByFile orders by the path an operator recognises, falling back to the agent's
// own path so that two copies of one library version keep a stable order.
func lessByFile(a, b Target) bool {
	if a.LibraryPath != b.LibraryPath {
		return a.LibraryPath < b.LibraryPath
	}
	return a.ProcPath < b.ProcPath
}

// Summary renders the discovery as a diagnostic an operator can act on.
//
// It names each file by the path the containers see, because that is the path that
// appears in an image and in a package listing; the process filesystem path is an
// implementation detail of how the agent reaches it. Container IDs are shortened to
// the prefix that kubectl and the container runtimes display.
func (d Discovery) Summary() string {
	if len(d.Targets) == 0 && len(d.Skipped) == 0 && d.Stripped == 0 {
		return "TLS libraries: none found on this node"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "TLS libraries: %d to attach, %d skipped", len(d.Targets), len(d.Skipped))
	if d.Stripped > 0 {
		fmt.Fprintf(&b, ", %d files define no symbols and could not be assessed", d.Stripped)
	}
	for _, t := range d.Targets {
		fmt.Fprintf(&b, "\n  attach %s (%s)", t.LibraryPath, shortIDs(t.Containers))
	}
	for _, s := range d.Skipped {
		fmt.Fprintf(&b, "\n  skip   %s (%s): %s", s.LibraryPath, shortIDs(s.Containers), s.Reason)
	}
	return b.String()
}

func shortIDs(containers []string) string {
	if len(containers) == 0 {
		return "no containers"
	}
	short := make([]string, 0, len(containers))
	for _, id := range containers {
		if len(id) > 12 {
			id = id[:12]
		}
		short = append(short, id)
	}
	return "containers " + strings.Join(short, " ")
}

// isTLSLibraryName reports whether a file is named like a TLS library. This only
// decides whether a file that cannot be attached to is worth reporting; a file that
// can be attached to is a target whatever it is called.
func isTLSLibraryName(base string) bool {
	return strings.HasPrefix(base, "libssl.") || strings.HasPrefix(base, "libssl-")
}

// Container ID forms written into a cgroup path by the runtimes we see. These are
// deliberately a local copy: the node monitor has its own, and the two are read at
// different times for different purposes, so coupling them would make a change to
// either a change to both.
var (
	scopeContainerIDRe = regexp.MustCompile(`(?:cri-containerd|docker|containerd)-([a-f0-9]{64})\.scope`)
	crioContainerIDRe  = regexp.MustCompile(`crio-([a-f0-9]{64})\.scope`)
	bareContainerIDRe  = regexp.MustCompile(`/([a-f0-9]{64})$`)
)

// readContainerID reads the container a process belongs to out of its cgroup file.
// A process with no cgroup file, or one naming no container, is not ours to measure.
func readContainerID(cgroupPath string) (string, bool) {
	f, err := os.Open(cgroupPath)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		for _, re := range []*regexp.Regexp{scopeContainerIDRe, crioContainerIDRe, bareContainerIDRe} {
			if m := re.FindStringSubmatch(line); m != nil {
				return m[1], true
			}
		}
	}
	return "", false
}

// mapping is one executable, file-backed mapping of a process.
type mapping struct {
	path string
	// deleted means the file is no longer at path.
	deleted bool
	// addresses names the mapping in the process's map_files directory.
	addresses string
}

// readMappedFiles reads the distinct executable, file-backed mappings of a process.
//
// Only executable mappings are considered, because those are the only ones where the
// code a uprobe would attach to actually lives. The same library appears several
// times in a memory map with different permissions, and attaching once per mapping
// would multiply the probes on a single file.
func readMappedFiles(mapsPath string) ([]mapping, error) {
	f, err := os.Open(mapsPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	type file struct {
		path    string
		deleted bool
	}
	seen := make(map[file]struct{})
	var out []mapping

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for i := 0; scanner.Scan() && i < maxMapEntries; i++ {
		m, ok := parseMapLine(scanner.Text())
		if !ok {
			continue
		}
		key := file{path: m.path, deleted: m.deleted}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, m)
	}
	// A read that ends early still reports what it read. The alternative is losing
	// every mapping of a process because its map file changed size underneath.
	return out, nil
}

// parseMapLine pulls the file path out of one memory map line, when the line
// describes an executable mapping of a file.
func parseMapLine(line string) (mapping, bool) {
	fields := strings.Fields(line)
	if len(fields) < 6 {
		// Anonymous memory, a stack, a heap: no file, nothing to attach to.
		return mapping{}, false
	}
	perms := fields[1]
	if len(perms) < 3 || perms[2] != 'x' {
		return mapping{}, false
	}

	// The path is the last field and may contain spaces, so it is taken from the
	// first slash rather than by splitting. Nothing earlier on the line contains one.
	slash := strings.IndexByte(line, '/')
	if slash < 0 {
		return mapping{}, false
	}
	path, deleted := strings.CutSuffix(strings.TrimSpace(line[slash:]), " (deleted)")

	// Low addresses are padded with zeros here and not in map_files.
	start, end, _ := strings.Cut(fields[0], "-")
	addresses := strings.TrimLeft(start, "0") + "-" + strings.TrimLeft(end, "0")
	return mapping{path: path, deleted: deleted, addresses: addresses}, true
}

// isPID reports whether a process filesystem entry names a process. The tree also
// holds self, thread-self and a pile of files, none of which have a memory map to
// read.
func isPID(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
