package nodemon

import (
	"bytes"
	"debug/buildinfo"
	"debug/elf"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// This file implements detection + passive version resolution for every runtime
// except the JVM: Node.js, .NET, Go, GraalVM native-image, Python, Ruby, Deno,
// Bun, Rust, and C/C++. Deliberately scoped to existence + version — no live heap/GC stats
// (none of these expose an hsperfdata-equivalent counters file), and nothing is
// ever executed: resolution only reads /proc pseudo-files and, where needed, a
// bounded prefix of the on-disk binary. The JVM keeps its own jvm_* pipeline
// because its payload (hsperfdata heap metrics, flag extraction) is richer.
//
// Two detection strategies exist because not every runtime is identifiable from
// comm/cmdline:
//
//   - table detectors (extraRuntimeDetectors): interpreters/launchers with a
//     stable process name — node, dotnet, python, ruby, deno, bun. Matched by
//     classifyRuntimeProcess during the /proc walk, same as java.
//   - probes (probeRuntimeProcess): compiled binaries named after the app — Go
//     binaries (detected via the embedded build info every Go binary carries),
//     GraalVM native-image binaries (detected via the SubstrateVM image-heap
//     ELF section), Rust, and, last, plain C/C++ (see probeNativeKind). Probing
//     opens the process's executable, so it only runs for processes that
//     already resolved to a Kubernetes container cgroup and were not classified
//     by comm/cmdline.

// runtime names reported in RuntimeProcessMetric.Runtime.
const (
	runtimeNameNodeJS  = "nodejs"
	runtimeNameDotnet  = "dotnet"
	runtimeNameGo      = "go"
	runtimeNameGraalVM = "graalvm-native-image"
	runtimeNamePython  = "python"
	runtimeNameRuby    = "ruby"
	runtimeNameDeno    = "deno"
	runtimeNameBun     = "bun"
	runtimeNameRust    = "rust"
	runtimeNameC       = "c"
	runtimeNameCPP     = "cpp"
	// runtimeNameJava is only ever reported for a JVM that has no hsperfdata
	// file — see the processKindJava branch in discoverRuntimeProcesses. A JVM
	// with hsperfdata goes to the dedicated JVMMetric pipeline instead and is
	// deliberately absent from this bucket, so the two never double-report the
	// same process.
	runtimeNameJava = "java"
)

// version sources reported in RuntimeProcessMetric.VersionSource.
const (
	runtimeVersionSourceEnv        = "env"
	runtimeVersionSourceMaps       = "maps"
	runtimeVersionSourceExePath    = "exe-path"
	runtimeVersionSourceComm       = "comm"
	runtimeVersionSourceBuildInfo  = "buildinfo"
	runtimeVersionSourceBinaryScan = "binary-scan"
	runtimeVersionSourceELFComment = "elf-comment"
	runtimeVersionSourceCmdline    = "cmdline"
)

// maxMapsReadBytes caps reads of /proc/<pid>/maps for version resolution. maps
// grows with the process's mapping count; 2MiB comfortably covers even very
// library-heavy processes, and the runtime shared objects we grep for (coreclr,
// libruby) load early so they sit near the front anyway.
const maxMapsReadBytes = 2 << 20 // 2MiB

var (
	// dotnetMapsVersionRe extracts the shared-framework version from a mapped
	// libcoreclr path, e.g. /usr/share/dotnet/shared/Microsoft.NETCore.App/8.0.11/libcoreclr.so
	dotnetMapsVersionRe = regexp.MustCompile(`/Microsoft\.NETCore\.App/(\d+\.\d+\.\d+[^/ ]*)/`)
	// rubyMapsVersionRe extracts the version from a mapped libruby, e.g. libruby.so.3.2.4
	rubyMapsVersionRe = regexp.MustCompile(`/libruby\.so\.(\d+\.\d+(?:\.\d+)?)`)
	// pythonExeVersionRe extracts the version baked into CPython's binary/link
	// name, e.g. python3.11 (comm truncates to 15 chars, which still fits).
	pythonExeVersionRe = regexp.MustCompile(`^python(\d+(?:\.\d+)?)$`)
	// denoUserAgentRe / bunUserAgentRe match the HTTP user-agent string each
	// runtime embeds in its own binary, e.g. "Deno/1.44.0", "Bun/1.1.8". Like the
	// Node.js release-URL scan, the extracted value is display-only telemetry —
	// see nodeReleaseURLRe for why these deliberately have no ^ anchor (the string
	// legitimately appears mid-binary).
	denoUserAgentRe = regexp.MustCompile(`Deno/(\d+\.\d+\.\d+)`)
	bunUserAgentRe  = regexp.MustCompile(`Bun/(\d+\.\d+\.\d+)`)
	// rustCommentVersionRe matches the toolchain stamp rustc writes into every
	// binary's ELF .comment section, e.g. "rustc version 1.88.0 (6b00bc388 2025-06-23)".
	// This is the toolchain version (the analog of Go's buildinfo version) — Rust
	// has no runtime, so there is nothing else to version.
	rustCommentVersionRe = regexp.MustCompile(`rustc version (\d+\.\d+\.\d+)`)
	// rustcPathMarkerRe matches the /rustc/<commit-hash>/ source-path prefix Rust
	// embeds in panic/backtrace metadata — the fallback detection signal for
	// binaries whose .comment section was stripped.
	rustcPathMarkerRe = regexp.MustCompile(`(/rustc/[0-9a-f]{40}/)`)
	// clangCommentVersionRe / gccCommentVersionRe match the compiler stamps in
	// an ELF .comment section, e.g. "clang version 17.0.6" (also "Ubuntu clang
	// version 18.1.3 (1ubuntu1)") and "GCC: (Debian 12.2.0-14) 12.2.0". The
	// version reported for C/C++ is this toolchain version, the analog of Rust's.
	clangCommentVersionRe = regexp.MustCompile(`clang version (\d+\.\d+\.\d+)`)
	gccCommentVersionRe   = regexp.MustCompile(`GCC: \([^)]*\) (\d+\.\d+(?:\.\d+)?)`)
	// javaPathVersionRe extracts a JDK version from a filesystem path that names
	// one, e.g. /usr/lib/jvm/java-21-openjdk/bin/java, /usr/lib/jvm/jdk-17.0.9,
	// /usr/lib/jvm/zulu11.60.19-ca-jdk11.0.17. Distro and vendor layouts all put
	// the major (and often the full) version in the JDK directory name. Used only
	// for JVMs with no hsperfdata, where java.property.java.version is
	// unavailable; a path that carries no version (Temurin's /opt/java/openjdk)
	// simply doesn't match and the caller falls through.
	javaPathVersionRe = regexp.MustCompile(`(?:java|jdk|jre)-?(\d+(?:[._]\d+)*)`)
	// graalVMVersionRe best-effort matches the GraalVM release string embedded in
	// native-image binaries, e.g. "GraalVM CE 22.3.1" or "Oracle GraalVM 21+35.1".
	graalVMVersionRe = regexp.MustCompile(`GraalVM (?:[A-Z]{2} )?(\d+(?:\.\d+)*(?:\+[\d.]+)?)`)

	// pythonCmdlineVersionRes / nodeCmdlineVersionRes extract a version from the
	// interpreter path in argv0, most precise first: version-manager install
	// dirs (uv's cpython-3.12.4-..., pyenv/asdf/mise .../python/3.12.1/, nvm
	// .../versions/node/v20.11.1/, volta/asdf/mise .../node/20.11.1/, the
	// official tarball's node-v20.11.1-linux-x64/), then CPython's versioned
	// binary name (python3.12).
	pythonCmdlineVersionRes = []*regexp.Regexp{
		regexp.MustCompile(`cpython-(\d+\.\d+\.\d+)`),
		regexp.MustCompile(`/(?:versions|python)/(\d+\.\d+\.\d+)/`),
		regexp.MustCompile(`(?:^|/)python(\d+\.\d+)(?:/|$)`),
	}
	nodeCmdlineVersionRes = []*regexp.Regexp{
		regexp.MustCompile(`/(?:node|nodejs)/v?(\d+\.\d+\.\d+)/`),
		regexp.MustCompile(`node-v(\d+\.\d+\.\d+)`),
	}
)

const (
	nodeComm    = "node"
	nodeBinName = "node"
)

// nodeReleaseURLRe matches the release-URL string Node embeds in its own binary
// for process.release metadata, e.g.:
//
//	https://nodejs.org/download/release/v20.11.1/node-v20.11.1.tar.gz
//
// This is deliberately anchored on Node's own release metadata rather than a
// generic semver pattern — a bare `v\d+\.\d+\.\d+` regex would also match the
// V8/OpenSSL/ICU/uv version strings baked into the same binary. The literal
// `https://` prefix anchors the host boundary so this can't match a lookalike
// domain like `evilnodejs.org/download/release/...` appearing elsewhere in the
// scanned bytes.
//
// CodeQL still flags this as go/regex/missing-regexp-anchor since the query
// looks for a syntactic `^`/`\A`/`\b` anchor and doesn't reason about literal
// prefixes. A real `^`/`\A` anchor isn't applicable here — the string legitimately
// appears mid-file, not at a fixed offset — and there is no meaningful security
// impact to suppress: the extracted value is display-only telemetry (version),
// never fetched or used for any trust/redirect/file-path decision. A crafted
// binary could at worst cause a wrong version number to be reported for that
// binary's own container — no escalation, no cross-tenant effect. Dismissed as a
// false positive on the code-scanning alert directly (this repo runs CodeQL via
// Default Setup, which doesn't honor inline `codeql[...]` suppression comments —
// that's an Advanced Setup-only feature).
var nodeReleaseURLRe = regexp.MustCompile(`https://nodejs\.org/download/release/v(\d+\.\d+\.\d+)/`)

// maxBinaryScanBytes bounds the read-only binary version scans (Node.js release
// URL, Deno/Bun user agents, GraalVM release string).
//
// Sized for the worst known case, Node.js: measured empirically against the
// official node:{18,20,22,24}-slim Docker Hub images, the release-URL string
// sits at 30-45MB into an 91-122MB binary (it scales with binary size, not a
// fixed offset — it is NOT near the head or tail of the file). 64MiB covers all
// four with ~20MB of margin over the largest observed offset. Best-effort: as
// Node's binary keeps growing across releases, this may eventually need to grow
// too — the runtime-metrics-kind CI workflow exercises this against a real
// image on every PR specifically to catch that regression before it reaches
// production. The scan streams in fixed-size chunks (see scanFileSubmatch), so
// this cap bounds I/O, not memory.
const maxBinaryScanBytes = 64 << 20 // 64MiB

// isNodeProcess returns true if the process comm is "node" or its first cmdline
// argument is a binary named "node".
func isNodeProcess(comm, cmdline string) bool {
	if comm == nodeComm {
		return true
	}
	parts := strings.Fields(cmdline)
	if len(parts) == 0 {
		return false
	}
	return filepath.Base(parts[0]) == nodeBinName
}

// resolveJavaVersion resolves a JVM's version without hsperfdata, for the
// processes the dedicated JVM pipeline has to skip (no perf file to read
// java.property.java.version from). Four passive sources, in descending order
// of precision:
//
//	JAVA_VERSION env — set by eclipse-temurin, the Alpine openjdk packages and
//	  images built on them (openzipkin/zipkin-slim among them), and carries the
//	  full version ("21.0.7_p6").
//	/proc/<pid>/exe — distro JDK layouts name the version in the directory
//	  (/usr/lib/jvm/java-21-openjdk/bin/java), usually major-only.
//	JAVA_HOME env — same shape, for images whose exe path is version-free
//	  (Temurin's /opt/java/openjdk/bin/java).
//	argv0 in /proc/<pid>/cmdline — same shape again; the only one of the four
//	  readable without root or CAP_SYS_PTRACE.
//
// Nothing is executed: `java -version` would fork a second JVM per scrape.
func resolveJavaVersion(pidDir string) (version, source string) {
	if v := envVersion(pidDir, "JAVA_VERSION"); v != "" {
		return v, runtimeVersionSourceEnv
	}
	if exe := resolveExePath(pidDir); exe != "" {
		if m := javaPathVersionRe.FindStringSubmatch(exe); len(m) == 2 {
			return m[1], runtimeVersionSourceExePath
		}
	}
	if home := envVersion(pidDir, "JAVA_HOME"); home != "" {
		if m := javaPathVersionRe.FindStringSubmatch(home); len(m) == 2 {
			return m[1], runtimeVersionSourceEnv
		}
	}
	if v := cmdlineVersion(pidDir, javaPathVersionRe); v != "" {
		return v, runtimeVersionSourceCmdline
	}
	return "", ""
}

// resolveNodeVersion best-effort resolves the Node.js version: NODE_VERSION env
// var (official Docker Hub node images), else a streamed scan of the on-disk
// binary for the release-URL string Node embeds for its own process.release
// metadata, else a version-manager path in argv0. Never executes the binary.
// Returns ("", "") if nothing resolves.
func resolveNodeVersion(pidDir string) (version, source string) {
	if v := envVersion(pidDir, "NODE_VERSION"); v != "" {
		return v, runtimeVersionSourceEnv
	}
	if v, src := scanBinaryVersion(pidDir, nodeReleaseURLRe); v != "" {
		return v, src
	}
	if v := cmdlineVersion(pidDir, nodeCmdlineVersionRes...); v != "" {
		return v, runtimeVersionSourceCmdline
	}
	return "", ""
}

// runtimeDetector describes a runtime identifiable from comm/cmdline (an
// interpreter or launcher with a stable process name) plus its passive version
// resolver.
type runtimeDetector struct {
	name           string
	kind           processKind
	match          func(comm, cmdline string) bool
	resolveVersion func(pidDir string) (version, source string)
}

// extraRuntimeDetectors is the table of comm/cmdline-classifiable runtimes
// beyond java (which keeps its dedicated hsperfdata pipeline).
var extraRuntimeDetectors = []runtimeDetector{
	{
		name:           runtimeNameNodeJS,
		kind:           processKindNode,
		match:          isNodeProcess,
		resolveVersion: resolveNodeVersion,
	},
	{
		name:           runtimeNameDotnet,
		kind:           processKindDotnet,
		match:          commOrArgv0Matcher(func(s string) bool { return s == "dotnet" }),
		resolveVersion: resolveDotnetVersion,
	},
	{
		name:           runtimeNamePython,
		kind:           processKindPython,
		match:          commOrArgv0Matcher(isPythonName),
		resolveVersion: resolvePythonVersion,
	},
	{
		name:           runtimeNameRuby,
		kind:           processKindRuby,
		match:          commOrArgv0Matcher(func(s string) bool { return s == "ruby" }),
		resolveVersion: resolveRubyVersion,
	},
	{
		name:           runtimeNameDeno,
		kind:           processKindDeno,
		match:          commOrArgv0Matcher(func(s string) bool { return s == "deno" }),
		resolveVersion: resolveDenoVersion,
	},
	{
		name:           runtimeNameBun,
		kind:           processKindBun,
		match:          commOrArgv0Matcher(func(s string) bool { return s == "bun" }),
		resolveVersion: resolveBunVersion,
	},
}

// runtimeNameForKind maps a processKind to the runtime name reported to the
// control plane. java is included for the hsperfdata-less fallback only — a JVM
// with hsperfdata is reported through its own metric type and pipeline, and
// never reaches this bucket.
func runtimeNameForKind(kind processKind) string {
	switch kind {
	case processKindJava:
		return runtimeNameJava
	case processKindNode:
		return runtimeNameNodeJS
	case processKindDotnet:
		return runtimeNameDotnet
	case processKindGo:
		return runtimeNameGo
	case processKindGraalVM:
		return runtimeNameGraalVM
	case processKindPython:
		return runtimeNamePython
	case processKindRuby:
		return runtimeNameRuby
	case processKindDeno:
		return runtimeNameDeno
	case processKindBun:
		return runtimeNameBun
	case processKindRust:
		return runtimeNameRust
	case processKindC:
		return runtimeNameC
	case processKindCPP:
		return runtimeNameCPP
	default:
		return ""
	}
}

// resolveRuntimeVersion dispatches to the per-runtime passive version resolver.
func resolveRuntimeVersion(kind processKind, pidDir string) (version, source string) {
	switch kind {
	case processKindJava:
		return resolveJavaVersion(pidDir)
	case processKindGo:
		return resolveGoVersion(pidDir)
	case processKindGraalVM:
		return resolveGraalVMVersion(pidDir)
	case processKindRust:
		return resolveRustVersion(pidDir)
	case processKindC, processKindCPP:
		return resolveNativeVersion(pidDir)
	default:
		for _, d := range extraRuntimeDetectors {
			if d.kind == kind {
				return d.resolveVersion(pidDir)
			}
		}
	}
	return "", ""
}

// commOrArgv0Matcher builds a match func that applies nameMatch to the process
// comm and to the basename of the first cmdline argument, the same shape
// isJavaProcess/isNodeProcess use.
func commOrArgv0Matcher(nameMatch func(string) bool) func(comm, cmdline string) bool {
	return func(comm, cmdline string) bool {
		if nameMatch(comm) {
			return true
		}
		parts := strings.Fields(cmdline)
		if len(parts) == 0 {
			return false
		}
		return nameMatch(filepath.Base(parts[0]))
	}
}

// classifyExtraRuntime classifies a process against the table of generic runtime
// detectors. Returns processKindUnknown if none match.
func classifyExtraRuntime(comm, cmdline string) processKind {
	for _, d := range extraRuntimeDetectors {
		if d.match(comm, cmdline) {
			return d.kind
		}
	}
	return processKindUnknown
}

// isPythonName matches python, python3, python3.11, ...
func isPythonName(s string) bool {
	return s == "python" || pythonExeVersionRe.MatchString(s)
}

// probeCacheEntry is the memoized result of probing a (container, executable)
// pair, with the same bounded-retry semantics as version caching: an unknown
// result is re-probed a few times (a .NET apphost may not have mapped
// libcoreclr yet in its first observed cycle) and then pinned.
type probeCacheEntry struct {
	Kind     processKind
	Attempts int
}

// newMemoizedProbe wraps inner with a per-cycle memo seeded from prev, so a
// long-lived unclassifiable process (nginx, postgres, any static binary) pays
// the executable inspection once, not on every scrape cycle. The cache key is
// containerID + the exe link target: same-container processes with different
// executables are probed independently, and the rebuilt map returned alongside
// the probe drops entries for containers/processes that are gone.
func newMemoizedProbe(prev map[string]probeCacheEntry, inner func(e procEntry) processKind) (func(e procEntry) processKind, map[string]probeCacheEntry) {
	next := make(map[string]probeCacheEntry)
	probe := func(e procEntry) processKind {
		exeTarget, err := os.Readlink(filepath.Join(e.PidDir, "exe"))
		if err != nil || exeTarget == "" {
			// Unreadable exe is transient (process exiting, permissions) — probe
			// without caching so it isn't pinned as unknown.
			return inner(e)
		}
		key := e.ContainerID + "|" + exeTarget

		entry, cached := next[key]
		if !cached {
			entry, cached = prev[key]
		}
		if !cached || (entry.Kind == processKindUnknown && entry.Attempts < maxVersionResolveAttempts) {
			entry = probeCacheEntry{Kind: inner(e), Attempts: entry.Attempts + 1}
		}
		next[key] = entry
		return entry.Kind
	}
	return probe, next
}

// probeRuntimeProcess identifies runtimes that can't be classified from
// comm/cmdline because the binary is named after the application: Go binaries,
// GraalVM native images, Rust binaries, and .NET apphost launchers. It only
// reads the executable's headers/sections (and, as a last resort, a bounded
// streamed scan of its content) via the /proc/<pid>/exe magic link — nothing is
// executed. Called by the /proc walk only for processes that already resolved
// to a container cgroup, so host daemons are never probed. Checks are ordered
// cheapest-first; results are memoized per (container, exe) by newMemoizedProbe.
func probeRuntimeProcess(e procEntry) processKind {
	exePath := filepath.Join(e.PidDir, "exe")

	// Interpreters often run under a script-named comm (gunicorn, celery, puma,
	// rails, npm...) — comm/cmdline show the script, but readlink(exe) still
	// points at the real interpreter binary.
	switch base := exeBasename(e.PidDir); {
	case isPythonName(base):
		return processKindPython
	case base == "ruby":
		return processKindRuby
	case base == nodeBinName:
		return processKindNode
	case isNativeWrapperName(base):
		// Shells, init shims and idle helpers are C binaries, but they are not
		// the workload, and reporting them would tag nearly every container as
		// C (see nativeWrapperNames). Returned before the expensive checks below.
		return processKindUnknown
	}

	// Every Go binary embeds build info (module + toolchain version) in a
	// dedicated section; buildinfo.ReadFile reads only the file headers and that
	// section, so this is cheap even for large binaries.
	if _, err := buildinfo.ReadFile(exePath); err == nil {
		return processKindGo
	}

	// Section/comment-level ELF checks: GraalVM native-image and Rust.
	if kind := probeELFKind(exePath); kind != processKindUnknown {
		return kind
	}

	// .NET's default deployment shape is an apphost: a small native launcher
	// named after the app (comm "myapp", no "dotnet" anywhere in cmdline) that
	// loads libcoreclr. The mapped coreclr shared object is the reliable marker.
	//
	// The same holds for native hosts that embed an interpreter (uWSGI and
	// mod_wsgi-style servers embed libpython, Passenger-style ones libruby,
	// Electron-style ones libnode): the host binary is C, but the memory and
	// CPU behaviour that sizing decisions depend on is the interpreter's, so
	// they report as that runtime rather than falling through to C/C++.
	maps := readFileCapped(filepath.Join(e.PidDir, "maps"), maxMapsReadBytes)
	switch {
	case strings.Contains(maps, "/libcoreclr.so"):
		return processKindDotnet
	case strings.Contains(maps, "/libpython"):
		return processKindPython
	case strings.Contains(maps, "/libruby"):
		return processKindRuby
	case strings.Contains(maps, "/libnode.so"):
		return processKindNode
	}

	// Last resort (most expensive — bounded streamed content scan, memoized per
	// container/exe): Rust binaries whose .comment section was stripped still
	// embed /rustc/<commit-hash>/ source paths in their panic/backtrace
	// metadata. Best-effort: in very large Rust binaries these paths can sit
	// beyond the scan cap (measured 74MiB into vector's 118MiB binary), which is
	// why the .comment check above is the primary Rust signal.
	if v := scanFileSubmatch(exePath, maxBinaryScanBytes, rustcPathMarkerRe); v != "" {
		return processKindRust
	}

	// Whatever native ELF executable is left is C or C++.
	return probeNativeKind(exePath)
}

// nativeWrapperNames are executables (by exe basename) that run as their own
// process in many containers without being the workload: shells running an
// entrypoint script, PID-1 init shims, and the coreutils helpers those scripts
// park on. All are C, so without this list nearly every container would also
// report a C runtime, which is noise to the language filter and wrong for any
// per-runtime sizing rule (they use a few MiB and no CPU). busybox covers every
// applet in Alpine/BusyBox images, whose exe link always names busybox.
var nativeWrapperNames = map[string]struct{}{
	"sh": {}, "bash": {}, "dash": {}, "ash": {}, "zsh": {}, "ksh": {}, "mksh": {},
	"busybox": {}, "toybox": {},
	"tini": {}, "tini-static": {}, "dumb-init": {}, "catatonit": {}, "pause": {},
	"su-exec": {}, "s6-svscan": {}, "s6-supervise": {}, "runsvdir": {}, "runsv": {},
	"sleep": {}, "tail": {}, "cat": {}, "env": {}, "timeout": {}, "nohup": {}, "coreutils": {},
}

func isNativeWrapperName(s string) bool {
	_, ok := nativeWrapperNames[s]
	return ok
}

// maxRodataScanBytes bounds the .rodata marker scan in probeNativeKind. Large
// C++ servers (envoy) carry tens of MiB of read-only data.
const maxRodataScanBytes = 64 << 20 // 64MiB

// Read-only-data markers probeNativeKind looks for. Each is a string literal the
// language's standard library always compiles in, and strip cannot remove
// .rodata, so they survive the stripped release builds distro packages ship
// (Debian's dh_strip also deletes .comment, which is why .comment alone is not
// the C/C++ detection signal).
var (
	// The Itanium-ABI typeinfo name of std::exception, emitted by both
	// libstdc++ and libc++abi: present in any binary carrying a C++ runtime,
	// including ones that link it statically (envoy, -static-libstdc++ builds),
	// where DT_NEEDED names no libstdc++.
	cppRuntimeMarker = []byte("St9exception")
	// The env var Rust's std reads to decide on backtraces. A second Rust
	// signal for stripped binaries whose /rustc/<hash>/ paths sit past the
	// file-prefix scan cap: .rodata is scanned from its own offset.
	rustRuntimeMarker = []byte("RUST_BACKTRACE")
	// The hostfxr entry point every .NET host (apphost and the single-file
	// host) looks up by name. Both hosts are C++ and link libstdc++: a
	// self-contained single-file app never maps a libcoreclr.so (the runtime
	// is inside the executable), and an apphost probed in the moment before it
	// maps libcoreclr would otherwise be pinned as C++ by the probe memo, which
	// only re-probes unknown results.
	dotnetHostMarker = []byte("hostfxr_main_startupinfo")
)

// probeNativeKind classifies a native ELF executable as C or C++, after every
// other runtime has been ruled out. C++ if it links a C++ standard library
// dynamically (DT_NEEDED libstdc++ / libc++, kept by strip) or carries one
// statically (cppRuntimeMarker in .rodata); C otherwise. A Rust or .NET marker
// found in the same scan wins, since those binaries also link libstdc++ or the
// C runtime. Returns processKindUnknown for a file that is not an ELF
// executable or shared object (scripts, data, a foreign format).
//
// Other native languages (Zig, Nim, Haskell, Swift, Fortran) have no marker
// here and report as C; none is common enough in containers to warrant one.
func probeNativeKind(path string) processKind {
	f, err := elf.Open(path)
	if err != nil {
		return processKindUnknown
	}
	defer func() {
		// close errors on a read-only probe are not actionable.
		_ = f.Close()
	}()
	if f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN {
		return processKindUnknown
	}

	cpp := false
	if libs, err := f.ImportedLibraries(); err == nil {
		for _, lib := range libs {
			switch {
			// An embedded interpreter linked at build time. The maps check in
			// probeRuntimeProcess sees it too, but maps needs root or
			// CAP_SYS_PTRACE (runtimeMetrics.runAsRoot=false) and DT_NEEDED
			// does not.
			case strings.HasPrefix(lib, "libpython"):
				return processKindPython
			case strings.HasPrefix(lib, "libruby"):
				return processKindRuby
			case strings.HasPrefix(lib, "libnode.so"):
				return processKindNode
			case strings.HasPrefix(lib, "libstdc++.so"), strings.HasPrefix(lib, "libc++.so"):
				cpp = true
			}
		}
	}

	found := scanELFRodataMarkers(f, maxRodataScanBytes, rustRuntimeMarker, dotnetHostMarker, cppRuntimeMarker)
	switch {
	case found[0]:
		return processKindRust
	case found[1]:
		return processKindDotnet
	case cpp || found[2]:
		return processKindCPP
	default:
		return processKindC
	}
}

// scanELFRodataMarkers reports which of markers occur in f's read-only data
// sections (.rodata and any .rodata.* the linker kept separate), reading at
// most maxBytes in total. Streamed in chunks, so memory stays at the chunk
// buffer whatever the section size.
func scanELFRodataMarkers(f *elf.File, maxBytes int64, markers ...[]byte) []bool {
	found := make([]bool, len(markers))
	overlap := 0
	for _, m := range markers {
		if len(m) > overlap {
			overlap = len(m)
		}
	}

	const chunkSize = 1 << 20 // 1MiB reads
	buf := make([]byte, overlap+chunkSize)
	remainingFound := len(markers)
	budget := maxBytes
	for _, s := range f.Sections {
		if s.Name != ".rodata" && !strings.HasPrefix(s.Name, ".rodata.") {
			continue
		}
		if s.Type == elf.SHT_NOBITS {
			continue
		}
		r := s.Open()
		carry := 0
		for budget > 0 && remainingFound > 0 {
			want := int64(chunkSize)
			if want > budget {
				want = budget
			}
			n, err := io.ReadFull(r, buf[carry:int64(carry)+want])
			budget -= int64(n)
			if n > 0 {
				valid := carry + n
				for i, m := range markers {
					if !found[i] && bytes.Contains(buf[:valid], m) {
						found[i] = true
						remainingFound--
					}
				}
				carry = overlap - 1
				if valid < carry {
					carry = valid
				}
				copy(buf, buf[valid-carry:valid])
			}
			if err != nil {
				break
			}
		}
		if budget <= 0 || remainingFound == 0 {
			break
		}
	}
	return found
}

// probeELFKind inspects the ELF sections of the binary at path for runtime
// markers: the SubstrateVM image-heap section (GraalVM native-image — Java
// workloads the hsperfdata-based JVM detector cannot see: no HotSpot, no perf
// counters file), and the rustc toolchain stamp in the .comment section (Rust).
// One ELF open covers both. Returns processKindUnknown for non-ELF files.
func probeELFKind(path string) processKind {
	f, err := elf.Open(path)
	if err != nil {
		return processKindUnknown
	}
	defer func() {
		// close errors on a read-only probe are not actionable.
		_ = f.Close()
	}()

	for _, s := range f.Sections {
		if strings.Contains(s.Name, "svm_heap") {
			return processKindGraalVM
		}
	}

	if comment := elfCommentData(f); rustCommentVersionRe.Match(comment) {
		return processKindRust
	}

	return processKindUnknown
}

// elfCommentData returns the contents of the ELF .comment section, or nil.
// The section is a few tens of bytes of toolchain stamps ("GCC: (GNU) 12.2.0",
// "rustc version 1.88.0 (...)"), but cap the read defensively since the size
// field is attacker-controlled in a crafted binary.
func elfCommentData(f *elf.File) []byte {
	s := f.Section(".comment")
	if s == nil || s.Size > 1<<16 {
		return nil
	}
	d, err := s.Data()
	if err != nil {
		return nil
	}
	return d
}

// resolveDotnetVersion resolves the .NET runtime version: DOTNET_VERSION env var
// (set by official mcr.microsoft.com/dotnet images), else the shared-framework
// version in the mapped libcoreclr path from /proc/<pid>/maps (covers
// framework-dependent apps; self-contained single-file apps may not resolve).
func resolveDotnetVersion(pidDir string) (version, source string) {
	if v := envVersion(pidDir, "DOTNET_VERSION"); v != "" {
		return v, runtimeVersionSourceEnv
	}
	maps := readFileCapped(filepath.Join(pidDir, "maps"), maxMapsReadBytes)
	if m := dotnetMapsVersionRe.FindStringSubmatch(maps); len(m) == 2 {
		return m[1], runtimeVersionSourceMaps
	}
	return "", ""
}

// resolveGoVersion reads the toolchain version embedded in every Go binary.
func resolveGoVersion(pidDir string) (version, source string) {
	bi, err := buildinfo.ReadFile(filepath.Join(pidDir, "exe"))
	if err != nil || bi.GoVersion == "" {
		return "", ""
	}
	// bi.GoVersion is e.g. "go1.22.4"; strip the prefix for a bare version.
	return strings.TrimPrefix(bi.GoVersion, "go"), runtimeVersionSourceBuildInfo
}

// resolveGraalVMVersion best-effort extracts the GraalVM release string embedded
// in a native-image binary. Detection (the SVM section) is the reliable signal;
// version is a bonus and may legitimately stay empty.
func resolveGraalVMVersion(pidDir string) (version, source string) {
	return scanBinaryVersion(pidDir, graalVMVersionRe)
}

// resolveRustVersion reads the rustc toolchain version from the executable's
// ELF .comment section. Empty for .comment-stripped binaries (detected via the
// /rustc/ path marker instead) — still reported as a detected Rust workload.
func resolveRustVersion(pidDir string) (version, source string) {
	f, err := elf.Open(filepath.Join(pidDir, "exe"))
	if err != nil {
		return "", ""
	}
	defer func() {
		// close errors on a read-only probe are not actionable.
		_ = f.Close()
	}()
	if m := rustCommentVersionRe.FindSubmatch(elfCommentData(f)); len(m) == 2 {
		return string(m[1]), runtimeVersionSourceELFComment
	}
	return "", ""
}

// resolveNativeVersion reads the compiler version from the executable's ELF
// .comment section, as "clang 17.0.6" or "gcc 12.2.0" (gcc and clang version
// numbers overlap, so the bare number would be ambiguous). clang wins when both
// stamps are present: a clang-built binary still carries the GCC stamp of the
// distro's crt startup objects. Empty when .comment was stripped (Debian
// packages) — the process is still reported as a detected C/C++ workload.
func resolveNativeVersion(pidDir string) (version, source string) {
	f, err := elf.Open(filepath.Join(pidDir, "exe"))
	if err != nil {
		return "", ""
	}
	defer func() {
		// close errors on a read-only probe are not actionable.
		_ = f.Close()
	}()
	comment := elfCommentData(f)
	if m := clangCommentVersionRe.FindSubmatch(comment); len(m) == 2 {
		return "clang " + string(m[1]), runtimeVersionSourceELFComment
	}
	if m := gccCommentVersionRe.FindSubmatch(comment); len(m) == 2 {
		return "gcc " + string(m[1]), runtimeVersionSourceELFComment
	}
	return "", ""
}

// resolvePythonVersion resolves the CPython version: PYTHON_VERSION env var
// (official docker library images carry the full x.y.z), else the major.minor
// baked into the executable name (readlink /proc/<pid>/exe → .../python3.11),
// else the same pattern on comm, else a versioned interpreter path in argv0.
func resolvePythonVersion(pidDir string) (version, source string) {
	if v := envVersion(pidDir, "PYTHON_VERSION"); v != "" {
		return v, runtimeVersionSourceEnv
	}
	if base := exeBasename(pidDir); base != "" {
		if m := pythonExeVersionRe.FindStringSubmatch(base); len(m) == 2 {
			return m[1], runtimeVersionSourceExePath
		}
	}
	comm := strings.TrimSpace(readProcFile(filepath.Join(pidDir, "comm")))
	if m := pythonExeVersionRe.FindStringSubmatch(comm); len(m) == 2 {
		return m[1], runtimeVersionSourceComm
	}
	if v := cmdlineVersion(pidDir, pythonCmdlineVersionRes...); v != "" {
		return v, runtimeVersionSourceCmdline
	}
	return "", ""
}

// resolveRubyVersion resolves the Ruby version: RUBY_VERSION env var (official
// docker library images), else the version suffix of the mapped libruby shared
// object (MRI dynamically links libruby.so.<x.y> in essentially all distro and
// docker-library builds).
func resolveRubyVersion(pidDir string) (version, source string) {
	if v := envVersion(pidDir, "RUBY_VERSION"); v != "" {
		return v, runtimeVersionSourceEnv
	}
	maps := readFileCapped(filepath.Join(pidDir, "maps"), maxMapsReadBytes)
	if m := rubyMapsVersionRe.FindStringSubmatch(maps); len(m) == 2 {
		return m[1], runtimeVersionSourceMaps
	}
	return "", ""
}

// resolveDenoVersion resolves the Deno version: DENO_VERSION env var, else the
// user-agent string ("Deno/x.y.z") Deno embeds in its own binary.
func resolveDenoVersion(pidDir string) (version, source string) {
	if v := envVersion(pidDir, "DENO_VERSION"); v != "" {
		return v, runtimeVersionSourceEnv
	}
	return scanBinaryVersion(pidDir, denoUserAgentRe)
}

// resolveBunVersion resolves the Bun version: BUN_VERSION env var, else the
// user-agent string ("Bun/x.y.z") Bun embeds in its own binary.
func resolveBunVersion(pidDir string) (version, source string) {
	if v := envVersion(pidDir, "BUN_VERSION"); v != "" {
		return v, runtimeVersionSourceEnv
	}
	return scanBinaryVersion(pidDir, bunUserAgentRe)
}

// envVersion reads a single version-bearing env var from /proc/<pid>/environ.
func envVersion(pidDir, key string) string {
	env := readEnvVars(filepath.Join(pidDir, "environ"), key)
	if env == nil {
		return ""
	}
	return strings.TrimSpace(env[key])
}

// cmdlineArgs returns the NUL-separated arguments of /proc/<pid>/cmdline.
func cmdlineArgs(pidDir string) []string {
	raw := strings.TrimRight(readProcFile(filepath.Join(pidDir, "cmdline")), "\x00")
	if raw == "" {
		return nil
	}
	return strings.Split(raw, "\x00")
}

// cmdlineVersion returns the first capture group of the first regexp in res
// that matches the process's argv0; res is tried in order, so the most precise
// pattern wins. Only argv0 is read: it names the interpreter (for a shebang
// script the kernel puts the interpreter there too), while later arguments are
// application paths and data that can contain an unrelated version, e.g.
// `node /cache/node/18.20.4/server.js`. Unlike environ, exe, maps and root/,
// cmdline is readable by any user, so this is the version source left when
// nodemon runs without root or CAP_SYS_PTRACE (runtimeMetrics.runAsRoot=false).
func cmdlineVersion(pidDir string, res ...*regexp.Regexp) string {
	args := cmdlineArgs(pidDir)
	if len(args) == 0 {
		return ""
	}
	for _, re := range res {
		if m := re.FindStringSubmatch(args[0]); len(m) == 2 {
			return m[1]
		}
	}
	return ""
}

// exeBasename returns the basename of the readlink target of /proc/<pid>/exe,
// or "" if unreadable.
func exeBasename(pidDir string) string {
	target := resolveExePath(pidDir)
	if target == "" {
		return ""
	}
	return filepath.Base(target)
}

// scanBinaryVersion streams a bounded prefix of the process's on-disk executable
// (via /proc/<pid>/root, same as the Node.js binary scan) through re and extracts
// its first capture group. Read-only; nothing is executed; memory is bounded by
// the scan's chunk buffer, not the prefix size.
func scanBinaryVersion(pidDir string, re *regexp.Regexp) (version, source string) {
	exePath := resolveExePath(pidDir)
	if exePath == "" {
		return "", ""
	}
	if v := scanFileSubmatch(exePath, maxBinaryScanBytes, re); v != "" {
		return v, runtimeVersionSourceBinaryScan
	}
	return "", ""
}
