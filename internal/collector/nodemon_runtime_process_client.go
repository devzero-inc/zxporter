package collector

import (
	"time"
)

// NodemonRuntimeProcessMetrics represents a single generic-runtime detection
// entry (.NET, Go, GraalVM native-image, Python, Ruby, Deno, Bun) returned in
// the "runtimes" bucket of the nodemon GET /container/runtime-metrics endpoint.
// Mirrors nodemon.RuntimeProcessMetric but is defined here to avoid importing
// the nodemon package.
type NodemonRuntimeProcessMetrics struct {
	Runtime     string `json:"runtime"`
	NodeName    string `json:"node_name"`
	Pod         string `json:"pod"`
	Namespace   string `json:"namespace"`
	Container   string `json:"container"`
	ContainerID string `json:"container_id"`
	PidHost     int    `json:"pid_host"`
	PidNS       int    `json:"pid_ns"`

	Version       string `json:"version,omitempty"`
	VersionSource string `json:"version_source,omitempty"`

	RawCmdline string `json:"raw_cmdline,omitempty"`

	// GoEnv mirrors nodemon.GoEnv: set only for runtime "go" when nodemon
	// could read the process's environ, nil when that is unknown.
	GoEnv *RuntimeGoEnv `json:"go_env,omitempty"`

	Timestamp time.Time `json:"timestamp"`
}

// RuntimeGoEnv is the GOMEMLIMIT / GOGC a Go process started with, read by
// nodemon from /proc/<pid>/environ and validated there against the syntax the
// Go runtime accepts. An empty field means the variable is not set (or holds a
// value the runtime ignores). The keys keep the env var names in both the
// nodemon response and the snapshot sent to dakr.
//
// It is not stripped when env var collection is disabled (see StripEnvVars):
// like the parsed JVM flags, it carries only a validated number or "off".
type RuntimeGoEnv struct {
	GOMEMLIMIT string `json:"GOMEMLIMIT,omitempty"`
	GOGC       string `json:"GOGC,omitempty"`
}

// IndexRuntimeProcessMetricsByContainer indexes generic-runtime metrics by
// (pod, container, namespace). Unlike the JVM/Node.js indexes, the value is a
// slice — a single container can legitimately host processes of more than one
// runtime (e.g. a Python entrypoint that spawns a Go sidecar binary).
func IndexRuntimeProcessMetricsByContainer(metrics []NodemonRuntimeProcessMetrics) map[gpuContainerKey][]NodemonRuntimeProcessMetrics {
	index := make(map[gpuContainerKey][]NodemonRuntimeProcessMetrics)
	for _, m := range metrics {
		key := gpuContainerKey{Pod: m.Pod, Container: m.Container, Namespace: m.Namespace}
		// Keep one entry per runtime per container — multiple processes of the
		// same runtime in one container add no signal. On collision prefer an
		// entry with a resolved version: /proc walk order is arbitrary, and a
		// container can host e.g. a versionless wrapper process alongside the
		// real, resolvable worker.
		replaced := false
		duplicate := false
		for i, existing := range index[key] {
			if existing.Runtime == m.Runtime {
				duplicate = true
				if existing.Version == "" && m.Version != "" {
					index[key][i] = m
					replaced = true
				}
				break
			}
		}
		if !duplicate && !replaced {
			index[key] = append(index[key], m)
		}
	}
	return index
}

// ContainerRuntimeProcess is the per-runtime detection attached to
// ContainerMetricsSnapshot.RuntimeProcesses.
type ContainerRuntimeProcess struct {
	Runtime       string `json:"runtime"`
	Version       string `json:"version,omitempty"`
	VersionSource string `json:"versionSource,omitempty"`
	RawCmdline    string `json:"rawCmdline,omitempty"`
	// GoEnv is absent when nodemon could not read the process's environ (or the
	// runtime is not Go), and an empty object when it could and neither
	// variable is set.
	GoEnv *RuntimeGoEnv `json:"goEnv,omitempty"`
}

// RuntimeProcessesFromNodemon converts the generic-runtime metric entries for a
// container into the snapshot attachment shape.
func RuntimeProcessesFromNodemon(metrics []NodemonRuntimeProcessMetrics) []ContainerRuntimeProcess {
	out := make([]ContainerRuntimeProcess, 0, len(metrics))
	for _, m := range metrics {
		out = append(out, ContainerRuntimeProcess{
			Runtime:       m.Runtime,
			Version:       m.Version,
			VersionSource: m.VersionSource,
			RawCmdline:    m.RawCmdline,
			GoEnv:         m.GoEnv,
		})
	}
	return out
}
