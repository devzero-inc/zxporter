package nodemon

import (
	"time"

	"github.com/devzero-inc/zxporter/internal/nodemon/goheap"
)

// RuntimeProcessMetric holds per-container detection for the generic runtimes
// (.NET, Go, GraalVM native-image, Python, Ruby, Deno, Bun) — everything beyond
// JVM and Node.js, which have their own dedicated metric types for historical
// and payload-shape reasons. Scoped to existence + version, same as Node.js.
type RuntimeProcessMetric struct {
	// Runtime is the detected runtime name: "nodejs" | "dotnet" | "go" |
	// "rust" | "c" | "cpp" | "graalvm-native-image" | "python" | "ruby" |
	// "deno" | "bun" | "java".
	//
	// "java" appears here only for a JVM with no hsperfdata file (it cannot
	// write /tmp/hsperfdata_<user>/<pid> — readOnlyRootFilesystem with no
	// writable /tmp, or -XX:-UsePerfData). Such a process has no heap metrics
	// to report, so it is surfaced as a plain runtime detection rather than
	// dropped; every other JVM goes to JVMMetric instead and never appears here.
	Runtime string `json:"runtime"`

	NodeName    string `json:"node_name"`
	Pod         string `json:"pod"`
	Namespace   string `json:"namespace"`
	Container   string `json:"container"`
	ContainerID string `json:"container_id"`
	PidHost     int    `json:"pid_host"`
	PidNS       int    `json:"pid_ns"`

	// Version is best-effort and passive (env var, /proc/<pid>/maps, embedded
	// build info, or a read-only binary scan depending on the runtime). Empty if
	// nothing resolves — the process is still reported as a detected workload.
	Version       string `json:"version,omitempty"`
	VersionSource string `json:"version_source,omitempty"` // "env" | "maps" | "exe-path" | "comm" | "buildinfo" | "binary-scan" | "elf-comment" | "cmdline"

	RawCmdline string `json:"raw_cmdline,omitempty"`

	// GoEnv is the GOMEMLIMIT / GOGC the process started with, set only for
	// runtime "go" when its environ is readable; nil means unknown (see GoEnv).
	GoEnv *GoEnv `json:"go_env,omitempty"`

	// GoHeap is the live heap, effective GOMEMLIMIT and GOGC measured by the
	// eBPF probe on the Go GC (see package goheap). Set only for runtime "go"
	// when the probe is enabled, attached to the process's executable, and has
	// seen at least one GC cycle; nil means unknown.
	GoHeap *goheap.GoHeap `json:"go_heap,omitempty"`

	Timestamp time.Time `json:"timestamp"`
}

// RuntimeProcess is a discovered generic-runtime process prior to version
// resolution (which the collector layer caches per container), the analog of
// JavaProcess for the probed/table-detected runtimes.
type RuntimeProcess struct {
	Kind        processKind
	Runtime     string
	PidHost     int
	PidNS       int
	ContainerID string
	CmdLine     string

	// PidDir is /proc/<pid> on procRoot, retained so the collector can resolve
	// the version without re-walking /proc.
	PidDir string
}
