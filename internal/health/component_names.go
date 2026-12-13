package health

// Component name constants used for HealthManager registration.
const (
	ComponentCollectorManager    = "collector_manager"
	ComponentBufferQueue         = "buffer_queue"
	ComponentDakrTransport       = "dakr_transport"
	ComponentMpaServer           = "mpa_server"
	ComponentPrometheus          = "prometheus"
	ComponentMonitor             = "monitor"
	ComponentEBPFTracer          = "ebpf_tracer"
	ComponentPodCache            = "pod_cache"
	ComponentKarpenterDeployment = "karpenter_deployment"
	ComponentGPURuntimeResolver  = "gpu_runtime_resolver"
	ComponentClusterSizer        = "cluster_sizer"
	ComponentMemoryPressure      = "memory_pressure"

	// ComponentNodemonCoverage reports, per container collection cycle, how
	// many nodes with pods nodemon served versus how many fell back to the
	// kubelet Summary API (CPU/memory only) or got no metrics at all. It is
	// registered by the container resource collector and DEGRADED when the
	// uncovered share exceeds 10% of nodes with pods.
	ComponentNodemonCoverage = "nodemon_coverage"

	// ComponentContainerRedMetrics covers the socket probe behind container RED
	// metrics. It is registered only when the feature is switched on, and is
	// DEREGISTERED rather than reported unhealthy when the kernel cannot support
	// the probe -- an unsupported kernel is a node that will never report, not a
	// node that is failing, and reporting it unhealthy would put a privileged
	// DaemonSet into a permanent alarm state it can do nothing about.
	ComponentContainerRedMetrics = "container_red_metrics"
)
