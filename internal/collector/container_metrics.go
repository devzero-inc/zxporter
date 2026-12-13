package collector

import corev1 "k8s.io/api/core/v1"

// ContainerMetricsSnapshot represents a strongly-typed snapshot of container resource metrics
type ContainerMetricsSnapshot struct {
	// Container identification
	ContainerName string `json:"containerName"`
	PodName       string `json:"podName"`
	PodUID        string `json:"podUid,omitempty"`
	Namespace     string `json:"namespace"`
	NodeName      string `json:"nodeName"`

	// Inferred Workload (Top-level owner)
	WorkloadName string `json:"workloadName,omitempty"`
	WorkloadKind string `json:"workloadKind,omitempty"`

	// CPU/Memory resource usage
	CpuUsageMillis   int64 `json:"cpuUsageMillis"`
	MemoryUsageBytes int64 `json:"memoryUsageBytes"`
	MemoryRssBytes   int64 `json:"memoryRssBytes"`

	// Memory cache/swap breakdown. Cache/swap come from cAdvisor; active/inactive
	// cache are derived (inactive = usage - workingSet, active = cache - inactive).
	MemoryCacheBytes         int64 `json:"memoryCacheBytes,omitempty"`
	MemorySwapBytes          int64 `json:"memorySwapBytes,omitempty"`
	MemoryActiveCacheBytes   int64 `json:"memoryActiveCacheBytes,omitempty"`
	MemoryInactiveCacheBytes int64 `json:"memoryInactiveCacheBytes,omitempty"`

	// Runtime-aware cgroup signals (Plane 0), read directly from /sys/fs/cgroup by
	// zxporter-nodemon. Cumulative Int64 kernel counters (window rate = last-first).
	// Tags must exactly match dakr's ContainerMetricResponse.
	CfsPeriods             int64 `json:"cfsPeriods,omitempty"`
	CfsThrottledPeriods    int64 `json:"cfsThrottledPeriods,omitempty"`
	CfsThrottledUsec       int64 `json:"cfsThrottledUsec,omitempty"`
	MemoryEventsMax        int64 `json:"memoryEventsMax,omitempty"`
	CpuPressureSomeUsec    int64 `json:"cpuPressureSomeUsec,omitempty"`
	MemoryPressureSomeUsec int64 `json:"memoryPressureSomeUsec,omitempty"`
	MemoryPressureFullUsec int64 `json:"memoryPressureFullUsec,omitempty"`
	// RuntimeCountersMissing is true when the counters above are unknown rather
	// than zero: this container's node was read through the kubelet fallback,
	// not nodemon. Omitted when false, so dakr reads an agent that predates the
	// field exactly as before.
	RuntimeCountersMissing bool `json:"runtimeCountersMissing,omitempty"`

	// Resource requests and limits
	CpuRequestMillis   int64 `json:"cpuRequestMillis"`
	CpuLimitMillis     int64 `json:"cpuLimitMillis"`
	MemoryRequestBytes int64 `json:"memoryRequestBytes"`
	MemoryLimitBytes   int64 `json:"memoryLimitBytes"`

	// Labels from the pod for correlation
	PodLabels map[string]string `json:"podLabels"`

	// Container metadata for reference
	ContainerImage string `json:"containerImage"`

	// Status info
	ContainerRunning      bool   `json:"containerRunning"`
	ContainerRestarts     bool   `json:"containerRestarts"`
	RestartCount          int64  `json:"restartCount"`
	LastTerminationReason string `json:"lastTerminationReason"`

	// Network metrics (pod-level aggregated - shared across all containers in pod)
	// NetworkMetricsArePodLevel indicates that network metrics represent the entire pod,
	// not just this container. In Kubernetes, network metrics are only available at the
	// pod level because all containers share the same network namespace.
	NetworkMetricsArePodLevel bool    `json:"networkMetricsArePodLevel,omitempty"`
	PodContainerCount         int     `json:"podContainerCount,omitempty"` // Number of containers in the pod
	NetworkReceiveBytes       float64 `json:"networkReceiveBytes,omitempty"`
	NetworkTransmitBytes      float64 `json:"networkTransmitBytes,omitempty"`
	NetworkReceivePackets     float64 `json:"networkReceivePackets,omitempty"`
	NetworkTransmitPackets    float64 `json:"networkTransmitPackets,omitempty"`
	NetworkReceiveErrors      float64 `json:"networkReceiveErrors,omitempty"`
	NetworkTransmitErrors     float64 `json:"networkTransmitErrors,omitempty"`
	NetworkReceiveDropped     float64 `json:"networkReceiveDropped,omitempty"`
	NetworkTransmitDropped    float64 `json:"networkTransmitDropped,omitempty"`

	// I/O metrics
	FsReadBytes  float64 `json:"fsReadBytes,omitempty"`
	FsWriteBytes float64 `json:"fsWriteBytes,omitempty"`
	FsReads      float64 `json:"fsReads,omitempty"`
	FsWrites     float64 `json:"fsWrites,omitempty"`

	// CPU throttle metrics from CFS bandwidth controller
	CpuThrottledFraction float64 `json:"cpuThrottledFraction,omitempty"`

	// GPU metrics
	GpuUsage                 interface{} `json:"gpuUsage,omitempty"`
	GpuMetricsCount          interface{} `json:"gpuMetricsCount,omitempty"`
	GpuUtilizationPercentage interface{} `json:"gpuUtilizationPercentage,omitempty"`
	GpuMemoryUsedMb          interface{} `json:"gpuMemoryUsedMb,omitempty"`
	GpuMemoryFreeMb          interface{} `json:"gpuMemoryFreeMb,omitempty"`
	GpuPowerUsageWatts       interface{} `json:"gpuPowerUsageWatts,omitempty"`
	GpuTemperatureCelsius    interface{} `json:"gpuTemperatureCelsius,omitempty"`
	GpuSMClockMHz            interface{} `json:"gpuSMClockMHz,omitempty"`
	GpuMemClockMHz           interface{} `json:"gpuMemClockMHz,omitempty"`
	GpuModels                interface{} `json:"gpuModels,omitempty"`
	GpuUUIDs                 interface{} `json:"gpuUUIDs,omitempty"`
	GpuRequestCount          interface{} `json:"gpuRequestCount,omitempty"`
	GpuLimitCount            interface{} `json:"gpuLimitCount,omitempty"`
	GpuTotalMemoryMb         interface{} `json:"gpuTotalMemoryMb,omitempty"`
	IndividualGPUMetrics     string      `json:"individualGPUMetrics,omitempty"` // JSON string

	// JVM metrics (from zxporter-nodemon /container/jvm-metrics)
	JvmJavaCommand        string `json:"jvmJavaCommand,omitempty"`
	JvmJavaVersion        string `json:"jvmJavaVersion,omitempty"`
	JvmHeapSizeBytes      int64  `json:"jvmHeapSizeBytes,omitempty"`
	JvmHeapUsedBytes      int64  `json:"jvmHeapUsedBytes,omitempty"`
	JvmHeapMaxSizeBytes   int64  `json:"jvmHeapMaxSizeBytes,omitempty"`
	JvmRawCmdline         string `json:"jvmRawCmdline,omitempty"`
	JvmFlagsExtractedJSON string `json:"jvmFlagsExtractedJson,omitempty"`
	JvmFlagSourcesJSON    string `json:"jvmFlagSourcesJson,omitempty"`

	// Node.js detection (from zxporter-nodemon /container/nodejs-metrics). Scoped to
	// existence + version for now — no heap/flags capture (no hsperfdata equivalent for V8).
	// Runtime detection (from zxporter-nodemon /container/runtime-metrics
	// "runtimes" bucket): Node.js, .NET, Go, GraalVM native-image, Python, Ruby,
	// Deno, Bun. One entry per detected runtime in the container; existence +
	// best-effort version. JVM stays on the dedicated Jvm* fields above because
	// its payload (hsperfdata heap metrics, flag extraction) is richer and
	// already shipped.
	RuntimeProcesses []ContainerRuntimeProcess `json:"runtimeProcesses,omitempty"`
}

// BuildOOMSnapshot constructs a ContainerMetricsSnapshot for an OOM event.
// Used by both the PodCollector (informer fast path) and OOMReconciler (sweep path)
// to ensure consistent snapshot construction.
func BuildOOMSnapshot(pod *corev1.Pod, cs corev1.ContainerStatus) *ContainerMetricsSnapshot {
	workloadName, workloadKind := getWorkloadInfo(pod)
	requestBytes, limitBytes := getContainerResources(pod, cs.Name)

	var cpuRequestMillis, cpuLimitMillis int64
	for _, c := range pod.Spec.Containers {
		if c.Name == cs.Name {
			if req := c.Resources.Requests.Cpu(); req != nil {
				cpuRequestMillis = req.MilliValue()
			}
			if lim := c.Resources.Limits.Cpu(); lim != nil {
				cpuLimitMillis = lim.MilliValue()
			}
			break
		}
	}

	return &ContainerMetricsSnapshot{
		ContainerName:         cs.Name,
		PodName:               pod.Name,
		PodUID:                string(pod.UID),
		Namespace:             pod.Namespace,
		NodeName:              pod.Spec.NodeName,
		WorkloadName:          workloadName,
		WorkloadKind:          workloadKind,
		CpuRequestMillis:      cpuRequestMillis,
		CpuLimitMillis:        cpuLimitMillis,
		MemoryUsageBytes:      limitBytes, // OOM means usage >= limit
		MemoryRequestBytes:    requestBytes,
		MemoryLimitBytes:      limitBytes,
		PodLabels:             pod.Labels,
		ContainerRunning:      cs.State.Running != nil,
		ContainerRestarts:     cs.RestartCount > 0,
		RestartCount:          int64(cs.RestartCount),
		LastTerminationReason: ReasonOOMKilled,
	}
}
