// internal/collector/container_resource_collector.go
package collector

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/devzero-inc/zxporter/internal/health"
	telemetry_logger "github.com/devzero-inc/zxporter/internal/logger"
	"github.com/devzero-inc/zxporter/internal/nodemon"
	"github.com/devzero-inc/zxporter/internal/version"
	"github.com/go-logr/logr"
	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	appslisters "k8s.io/client-go/listers/apps/v1"
	batchlisters "k8s.io/client-go/listers/batch/v1"
	"k8s.io/client-go/tools/cache"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"
	metricsv1 "k8s.io/metrics/pkg/client/clientset/versioned"

	gen "github.com/devzero-inc/zxporter/gen/api/v1"
)

// ContainerResourceCollectorConfig holds configuration for the resource collector
type ContainerResourceCollectorConfig struct {
	// UpdateInterval specifies how often to collect metrics
	UpdateInterval time.Duration

	// DisableGPUMetrics determines whether to disable GPU metrics collection
	// Default is false, so metrics are collected by default
	DisableGPUMetrics bool
}

func strFromMap(m map[string]interface{}, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

func i64FromMap(m map[string]interface{}, key string) int64 {
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	default:
		return 0
	}
}

// throttleTracker tracks last emission time for CPU throttle events per container to avoid duplicates.
type throttleTracker struct {
	lastEmitted map[string]time.Time // key: "ns/pod/container" → last emit time
	mu          sync.Mutex
}

// ContainerResourceCollector collects container resource usage metrics
type ContainerResourceCollector struct {
	k8sClient       kubernetes.Interface
	metricsClient   *metricsv1.Clientset
	nodemonClient   *NodemonClient
	kubeletClient   *KubeletSummaryClient
	informerFactory informers.SharedInformerFactory
	podInformer     cache.SharedIndexInformer
	batchChan       chan CollectedResource   // Channel for individual resources -> input to batcher
	resourceChan    chan []CollectedResource // Channel for batched resources -> output from batcher
	batcher         *ResourcesBatcher
	stopCh          chan struct{}
	ticker          *time.Ticker
	config          ContainerResourceCollectorConfig
	namespaces      []string
	excludedPods    map[types.NamespacedName]bool
	logger          logr.Logger
	metrics         *TelemetryMetrics
	telemetryLogger telemetry_logger.Logger
	// healthManager receives the per-cycle nodemon_coverage status; nil until
	// SetHealthManager (see nodemon_coverage.go).
	healthManager *health.HealthManager

	// coverageDegradedStreak counts consecutive cycles whose nodemon coverage
	// was below threshold; see nodemonCoverageDegradedCycles. Only the
	// collection loop goroutine touches it.
	coverageDegradedStreak int

	mu       sync.RWMutex
	throttle throttleTracker
	// nodemonContainerMetricsCache holds pre-fetched container metrics from nodemon,
	// indexed by "namespace/podName", refreshed once per collection cycle.
	nodemonContainerMetricsCache map[string][]UnifiedContainerMetric
	// networkByteRates computes per-second rates from cumulative network byte counters
	// returned by kubelet stats/summary (which are totals, not rates).
	networkByteRates *nodemon.RateCalculator
	rsLister         appslisters.ReplicaSetLister
	rsInformer       cache.SharedIndexInformer
	// jobLister resolves a Job-owned pod to its CronJob. Its cache holds only
	// each Job's name and owner references (see jobOwnerOnlyTransform).
	jobLister   batchlisters.JobLister
	jobInformer cache.SharedIndexInformer

	// loopWG tracks collectResourcesLoop's goroutine so Stop() can wait for
	// an in-flight sweep to finish before closing batchChan. Closing stopCh
	// alone only stops the loop from starting its *next* sweep — a sweep
	// already in progress doesn't observe stopCh until it returns to the
	// loop's select. Without waiting here, Stop() could close batchChan
	// while the sweep is still sending on it, which panics the whole
	// process (or blocks forever, once batchChan is also nil'd out) — see
	// the identical issue NodeCollector had, fixed in #9411.
	loopWG sync.WaitGroup

	// gcCycles keeps each container's Go GC count growing across scrapes.
	gcCycles gcCycleCounter
}

// NewContainerResourceCollector creates a new collector for container resource metrics
func NewContainerResourceCollector(
	k8sClient kubernetes.Interface,
	metricsClient *metricsv1.Clientset,
	config ContainerResourceCollectorConfig,
	namespaces []string,
	excludedPods []ExcludedPod,
	maxBatchSize int, // Added parameter
	maxBatchTime time.Duration, // Added parameter
	logger logr.Logger,
	metrics *TelemetryMetrics,
	telemetryLogger telemetry_logger.Logger,
) *ContainerResourceCollector {
	// Convert excluded pods to a map for quicker lookups
	excludedPodsMap := make(map[types.NamespacedName]bool)
	for _, pod := range excludedPods {
		excludedPodsMap[types.NamespacedName{
			Namespace: pod.Namespace,
			Name:      pod.Name,
		}] = true
	}

	// Default update interval if not specified
	if config.UpdateInterval <= 0 {
		config.UpdateInterval = 10 * time.Second
	}

	// Create channels
	batchChan := make(
		chan CollectedResource,
		500,
	) // Keep original buffer size for individual items
	resourceChan := make(chan []CollectedResource, 200) // Buffer for batches

	// Create the batcher
	batcher := NewResourcesBatcher(
		maxBatchSize,
		maxBatchTime,
		batchChan,
		resourceChan,
		logger,
	)

	// Initialize nodemon client for auto-discovery in constructor
	// so IsAvailable() can check it before Start() is called.
	ns := os.Getenv("POD_NAMESPACE")
	if ns == "" {
		ns = defaultNamespace
	}
	nodemonClient := NewNodemonClient(k8sClient, ns, logger, 0)
	kubeletClient := NewKubeletSummaryClient(k8sClient, logger, 0)

	return &ContainerResourceCollector{
		k8sClient:        k8sClient,
		metricsClient:    metricsClient,
		nodemonClient:    nodemonClient,
		kubeletClient:    kubeletClient,
		batchChan:        batchChan,
		resourceChan:     resourceChan,
		batcher:          batcher,
		stopCh:           make(chan struct{}),
		config:           config,
		namespaces:       namespaces,
		excludedPods:     excludedPodsMap,
		logger:           logger.WithName("container-resource-collector"),
		metrics:          metrics,
		telemetryLogger:  telemetryLogger,
		throttle:         throttleTracker{lastEmitted: make(map[string]time.Time)},
		networkByteRates: nodemon.NewRateCalculator(),
	}
}

// Start begins the container resource collection process
func (c *ContainerResourceCollector) Start(ctx context.Context) error {
	c.logger.Info("Starting container resource collector",
		"namespaces", c.namespaces,
		"updateInterval", c.config.UpdateInterval,
		"disableGPUMetrics", c.config.DisableGPUMetrics)

	// Check if metrics client is available
	if c.metricsClient == nil {
		return fmt.Errorf("metrics client is not available, cannot collect container resources")
	}

	// Create informer factory (StripMetadataTransform applied via newInformerFactory).
	c.informerFactory = newInformerFactory(c.k8sClient, c.namespaces)

	// Create pod informer to maintain a cache of pod information
	c.podInformer = c.informerFactory.Core().V1().Pods().Informer()

	// Create ReplicaSet informer for workload resolution
	c.rsInformer = c.informerFactory.Apps().V1().ReplicaSets().Informer()
	c.rsLister = c.informerFactory.Apps().V1().ReplicaSets().Lister()

	// Job informer for CronJob resolution, on its own factory so its
	// owner-only transform applies to Jobs alone.
	jobFactory := newJobOwnerInformerFactory(c.k8sClient, c.namespaces)
	c.jobInformer = jobFactory.Batch().V1().Jobs().Informer()
	c.jobLister = jobFactory.Batch().V1().Jobs().Lister()

	// Start the informer factories
	c.informerFactory.Start(c.stopCh)
	jobFactory.Start(c.stopCh)

	// Wait for cache sync
	c.logger.Info("Waiting for informer caches to sync")
	if !cache.WaitForCacheSync(c.stopCh, c.podInformer.HasSynced, c.rsInformer.HasSynced, c.jobInformer.HasSynced) {
		return fmt.Errorf("timed out waiting for pod cache to sync")
	}
	c.logger.Info("Informer caches synced successfully")

	// Start the batcher after the cache is synced
	c.logger.Info("Starting resources batcher for container resources")
	c.batcher.start()

	// Start a ticker to collect resource metrics at regular intervals
	c.ticker = time.NewTicker(c.config.UpdateInterval)

	// Start the collection loop. loopWG lets Stop() wait for an in-flight
	// sweep to finish before closing batchChan — see the comment on
	// loopWG's field declaration.
	c.loopWG.Add(1)
	go c.collectResourcesLoop(ctx)

	// Monitor for context cancellation
	stopCh := c.stopCh
	go func() {
		select {
		case <-ctx.Done():
			c.Stop()
		case <-stopCh:
			// Channel was closed by Stop() method
		}
	}()

	return nil
}

// collectResourcesLoop collects container resource metrics at regular intervals
func (c *ContainerResourceCollector) collectResourcesLoop(ctx context.Context) {
	defer c.loopWG.Done()

	// Collect immediately on start
	c.collectAllContainerResources(ctx)

	// Then collect based on ticker
	for {
		select {
		case <-c.stopCh:
			return
		case <-c.ticker.C:
			c.collectAllContainerResources(ctx)
		}
	}
}

// collectAllContainerResources collects resource metrics for all containers
func (c *ContainerResourceCollector) collectAllContainerResources(ctx context.Context) {
	// Snapshot the pod informer cache up front, before the nodemon calls below
	// (buildPodMetricsFromNodemon, FetchAllContainerMetrics, FetchAllRuntimeMetrics —
	// all real network round trips that take real wall-clock time on large
	// clusters). The per-pod loop further down previously re-read the informer
	// cache by name *after* those calls, which raced against concurrent pod
	// deletions (e.g. spot instance terminations) and silently dropped that
	// pod's containers for the cycle. Looking up against a map captured before
	// the slow calls eliminates that race instead of narrowing it.
	podByKey := make(map[string]*corev1.Pod)
	if c.podInformer != nil {
		for _, obj := range c.podInformer.GetIndexer().List() {
			pod, ok := obj.(*corev1.Pod)
			if !ok {
				continue
			}
			podByKey[pod.Namespace+"/"+pod.Name] = pod
		}
	}

	// Fetch container resource metrics AND runtime (JVM/generic) metrics from
	// nodemon in a single composite request wave — one /v2/container/snapshot
	// call per nodemon pod instead of a /v2/container/metrics wave followed by a
	// /container/runtime-metrics wave. Both sections are served from nodemon's
	// background caches. The container metrics derive both the PodMetricsList
	// (CPU/memory) and the nodemonContainerMetricsCache (network/IO/throttle/GPU
	// lookups) from the same result (see #9417); the runtime section is indexed
	// further below.
	fetchStart := time.Now()
	snapshot, err := c.nodemonClient.FetchAllContainerSnapshots(ctx)
	if err != nil {
		if c.telemetryLogger != nil {
			c.telemetryLogger.Report(
				gen.LogLevel_LOG_LEVEL_ERROR,
				"ContainerResourceCollector",
				"Failed to get pod metrics",
				err,
				map[string]string{
					"namespaces":       fmt.Sprintf("%v", c.namespaces),
					"error_type":       "metrics_query_failed",
					"source":           "nodemon",
					"zxporter_version": version.Get().String(),
				},
			)
		}
		c.logger.Error(err, "Failed to get pod metrics", "source", "nodemon")
		// Neither nodemon nor the kubelet fallback ran, so every node with pods
		// got no metrics this cycle; report that rather than keep the last
		// cycle's verdict.
		cov := computeNodemonCoverage(podByKey, nil, nil, nil, time.Since(fetchStart))
		cov.DiscoveryFailed = true
		c.reportNodemonCoverage(cov)
		return
	}
	allContainerMetrics := snapshot.ContainerMetrics
	failedNodes := snapshot.FailedContainerNodes

	// Kubelet fallback: for any node that has pods but no nodemon pod — OR where
	// the nodemon pod is Running but failed to serve metrics — scrape the kubelet
	// Summary API directly so those containers still get CPU/memory metrics.
	fallbackMetrics := c.fallbackContainerMetrics(ctx, failedNodes)
	allContainerMetrics = append(allContainerMetrics, fallbackMetrics...)
	if nodemonNodes, err := c.nodemonClient.CoveredNodes(ctx); err == nil {
		cov := computeNodemonCoverage(
			podByKey, nodemonNodes, failedNodes, fallbackMetrics, time.Since(fetchStart))
		if cov.NodemonPods == 0 {
			c.classifyNoRunningNodemon(ctx, &cov)
		}
		c.reportNodemonCoverage(cov)
	}

	podMetricsList := buildPodMetricsListFromContainerMetrics(allContainerMetrics)
	c.nodemonContainerMetricsCache = indexContainerMetricsByPod(allContainerMetrics)

	if c.telemetryLogger != nil {
		c.telemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_INFO,
			"ContainerResourceCollector",
			"Successfully fetched pod metrics",
			nil,
			map[string]string{
				"pod_count":        fmt.Sprintf("%d", len(podMetricsList.Items)),
				"namespaces":       fmt.Sprintf("%v", c.namespaces),
				"source":           "nodemon",
				"composite_pods":   fmt.Sprintf("%d", snapshot.CompositeCount),
				"legacy_fallback":  fmt.Sprintf("%d", snapshot.LegacyFallbackCount),
				"event_type":       "metrics_query_success",
				"zxporter_version": version.Get().String(),
			},
		)
	}

	// Signal when nodemon pods served the legacy /v2/container/metrics +
	// /container/runtime-metrics endpoints instead of the composite
	// /v2/container/snapshot — i.e. this sweep paid the old two-request-wave
	// cost. Expected transiently during a nodemon rolling upgrade; a persistent
	// nonzero count means the fleet never converged to the composite path.
	if snapshot.LegacyFallbackCount > 0 {
		c.logger.Info("Container metrics served via legacy fallback (composite snapshot unavailable)",
			"legacyFallbackPods", snapshot.LegacyFallbackCount, "compositePods", snapshot.CompositeCount)
		if c.telemetryLogger != nil {
			c.telemetryLogger.Report(
				gen.LogLevel_LOG_LEVEL_WARN,
				"ContainerResourceCollector",
				"Container metrics served via legacy fallback instead of composite snapshot",
				nil,
				map[string]string{
					"collector_type":   c.GetType(),
					"legacy_fallback":  fmt.Sprintf("%d", snapshot.LegacyFallbackCount),
					"composite_pods":   fmt.Sprintf("%d", snapshot.CompositeCount),
					"event_type":       "nodemon_legacy_fallback",
					"zxporter_version": version.Get().String(),
				},
			)
		}
	}

	// JVM + Node.js metrics arrived in the same composite snapshot fetched above
	// (the runtime section), so there is no second request wave here. Runtime
	// detection is still gated node-side by the Helm value runtimeMetrics.enabled
	// — when disabled, nodemon reports the runtime section as disabled and the
	// snapshot carries no runtime data, so these indexes are simply empty.
	jvmIndex := IndexJVMMetricsByContainer(snapshot.RuntimeMetrics.JVM)
	runtimeProcessIndex := IndexRuntimeProcessMetricsByContainer(snapshot.RuntimeMetrics.Runtimes)
	c.gcCycles.apply(snapshot.RuntimeMetrics.Runtimes, runtimeProcessIndex)

	// Pods nodemon reported metrics for but that aren't in podByKey. This is
	// an expected race, not a failure: nodemon's /v2/container/metrics cache
	// refreshes on a fixed 30s ticker (cmd/zxporter-nodemon/main.go) while
	// this collector polls every 10s by default and snapshots the pod
	// informer -- a near-instant k8s watch -- fresh each cycle. A pod that
	// terminates disappears from podByKey almost immediately but can remain
	// in nodemon's stale response for up to ~30s. On a churny cluster this
	// happens routinely, so it's aggregated into one summary below instead
	// of one ERROR telemetry event per pod (see #9431).
	var missingPods []string

	// Process each pod's metrics
	for _, podMetrics := range podMetricsList.Items {
		// Skip excluded pods
		if c.isExcluded(podMetrics.Namespace, podMetrics.Name) {
			continue
		}

		// Get the pod object from the snapshot captured at the top of this cycle
		// (see podByKey above) rather than re-reading the informer cache here.
		pod, exists := podByKey[podMetrics.Namespace+"/"+podMetrics.Name]
		if !exists {
			missingPods = append(missingPods, podMetrics.Namespace+"/"+podMetrics.Name)
			continue
		}

		// Fetch network metrics from nodemon
		var networkMetrics map[string]float64
		if c.nodemonContainerMetricsCache != nil {
			networkMetrics = c.collectPodNetworkMetrics(ctx, pod)
		}

		// Process each container's metrics
		for _, containerMetrics := range podMetrics.Containers {

			var ioMetrics map[string]float64
			var gpuMetrics map[string]interface{}
			var throttleFraction float64

			// Collect CPU throttle metrics from nodemon
			if c.nodemonContainerMetricsCache != nil {
				throttleFraction = c.collectContainerCPUThrottleMetrics(ctx, pod, containerMetrics.Name)
			}

			// Emit CPU throttle event if fraction exceeds threshold
			if throttleFraction > 0.1 {
				c.emitCPUThrottleEvent(pod, containerMetrics, throttleFraction)
			}

			// Collect I/O metrics for this container from nodemon
			if c.nodemonContainerMetricsCache != nil {
				ioMetrics = c.collectContainerIOMetrics(ctx, pod, containerMetrics.Name)
			}

			// GPU metrics: requests/limits from pod spec + usage from nodemon
			gpuMetrics = make(map[string]interface{})
			if !c.config.DisableGPUMetrics {
				// GPU requests/limits from the pod spec (nvidia.com/gpu resource).
				// Search init containers too so native sidecars requesting GPUs
				// resolve (see findContainerSpec).
				if cs := findContainerSpec(pod, containerMetrics.Name); cs != nil {
					if cs.Resources.Requests != nil {
						if gpuReq, ok := cs.Resources.Requests[corev1.ResourceName("nvidia.com/gpu")]; ok {
							gpuMetrics["GPURequestCount"] = gpuReq.Value()
						}
					}
					if cs.Resources.Limits != nil {
						if gpuLim, ok := cs.Resources.Limits[corev1.ResourceName("nvidia.com/gpu")]; ok {
							gpuMetrics["GPULimitCount"] = gpuLim.Value()
						}
					}
				}

				// GPU usage metrics from nodemon unified endpoint
				if c.nodemonContainerMetricsCache != nil {
					key := pod.Namespace + "/" + pod.Name
					if containers, ok := c.nodemonContainerMetricsCache[key]; ok {
						for _, m := range containers {
							if m.Container == containerMetrics.Name && m.GPUUtilization > 0 {
								// GPUUsage is a fraction (0-1), not percentage — matches old behavior
								gpuMetrics["GPUUsage"] = m.GPUUtilization / 100.0
								gpuMetrics["GPUUtilizationPercentage"] = m.GPUUtilization
								gpuMetrics["GPUMemoryUsedMb"] = m.GPUMemoryUsedMiB
								gpuMetrics["GPUMemoryFreeMb"] = m.GPUMemoryFreeMiB
								gpuMetrics["GPUPowerUsageWatts"] = m.GPUPowerWatts
								gpuMetrics["GPUTemperatureCelsius"] = m.GPUTemperature
								gpuMetrics["GPUTotalMemoryMb"] = m.GPUMemoryUsedMiB + m.GPUMemoryFreeMiB
								// GPUMetricsCount = actual GPU device count from pod spec
								gpuCount := int64(1)
								if rc, ok := gpuMetrics["GPURequestCount"]; ok {
									if v, ok := rc.(int64); ok && v > 0 {
										gpuCount = v
									}
								}
								gpuMetrics["GPUMetricsCount"] = gpuCount
								break
							}
						}
					}
				}
			}

			// JVM metrics lookup (optional)
			jvmMetrics := make(map[string]interface{})
			if jvmIndex != nil {
				key := gpuContainerKey{
					Pod:       podMetrics.Name,
					Container: containerMetrics.Name,
					Namespace: podMetrics.Namespace,
				}
				if jm, ok := jvmIndex[key]; ok {
					jvmMetrics = JVMMetricsFromNodemon(jm)
				}
			}

			// Generic-runtime detection lookup (optional)
			var runtimeProcesses []ContainerRuntimeProcess
			if runtimeProcessIndex != nil {
				key := gpuContainerKey{
					Pod:       podMetrics.Name,
					Container: containerMetrics.Name,
					Namespace: podMetrics.Namespace,
				}
				if rm, ok := runtimeProcessIndex[key]; ok {
					runtimeProcesses = RuntimeProcessesFromNodemon(rm)
				}
			}

			// Process the container metrics with optional network/IO data
			c.processContainerMetrics(
				pod,
				containerMetrics,
				networkMetrics,
				ioMetrics,
				gpuMetrics,
				jvmMetrics,
				runtimeProcesses,
				throttleFraction,
			)
		}

	}

	// Surface the informer/nodemon cache race as one summary per cycle
	// rather than one ERROR per pod (see #9431).
	if len(missingPods) > 0 {
		c.logger.Info("Pods reported by nodemon but not found in informer cache",
			"count", len(missingPods), "pods", missingPods)
		if c.telemetryLogger != nil {
			// Cap the sample list: on a churny cluster missingPods can grow
			// large, and the exact same volume this fix targets would
			// otherwise bloat this one field instead of spamming many.
			// missing_count always carries the true total.
			const maxMissingPodsSample = 20
			sample := missingPods
			suffix := ""
			if len(sample) > maxMissingPodsSample {
				suffix = fmt.Sprintf(" (+%d more)", len(sample)-maxMissingPodsSample)
				sample = sample[:maxMissingPodsSample]
			}
			c.telemetryLogger.Report(
				gen.LogLevel_LOG_LEVEL_WARN,
				"ContainerResourceCollector",
				"Pods reported by nodemon but not found in informer cache",
				nil,
				map[string]string{
					"collector_type":   c.GetType(),
					"missing_count":    fmt.Sprintf("%d", len(missingPods)),
					"missing_pods":     fmt.Sprintf("%v", sample) + suffix,
					"event_type":       "pod_cache_miss_summary",
					"zxporter_version": version.Get().String(),
				},
			)
		}
	}
}

// findContainerSpec returns the spec for containerName, searching both regular
// containers and init containers. Native sidecars (init containers with
// restartPolicy: Always) and any currently-running init container are reported
// by the metrics source (nodemon / kubelet Summary API) under their container
// name, but their specs live in pod.Spec.InitContainers, not
// pod.Spec.Containers. A Containers-only lookup misses them, which previously
// dropped their metrics and logged a high-volume ERROR ("Container spec not
// found") with a stacktrace on every collection cycle. Returns nil only when
// the name matches neither slice (a transient pod-churn artifact).
func findContainerSpec(pod *corev1.Pod, containerName string) *corev1.Container {
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == containerName {
			return &pod.Spec.Containers[i]
		}
	}
	for i := range pod.Spec.InitContainers {
		if pod.Spec.InitContainers[i].Name == containerName {
			return &pod.Spec.InitContainers[i]
		}
	}
	return nil
}

// processContainerMetrics processes metrics for a single container
func (c *ContainerResourceCollector) processContainerMetrics(
	pod *corev1.Pod,
	containerMetrics metricsv1beta1.ContainerMetrics,
	networkMetrics map[string]float64,
	ioMetrics map[string]float64,
	gpuMetrics map[string]interface{},
	jvmMetrics map[string]interface{},
	runtimeProcesses []ContainerRuntimeProcess,
	throttleFraction float64,
) {
	// Find the container spec in the pod, including init containers so native
	// sidecars and running init containers resolve instead of being dropped
	// (see findContainerSpec).
	containerSpec := findContainerSpec(pod, containerMetrics.Name)
	if containerSpec == nil {
		// Expected transient condition (pod churn), not an error: the metrics
		// source reported a container name that is in neither Containers nor
		// InitContainers. Logged at V(1)/Debug without a stacktrace to avoid
		// the ERROR-level, stacktrace-per-line spam this used to produce for
		// every init/sidecar container on every cycle.
		c.logger.V(1).Info("Container spec not found; skipping container",
			"namespace", pod.Namespace,
			"pod", pod.Name,
			"container", containerMetrics.Name)
		return
	}

	// Get container status
	var containerStatus *corev1.ContainerStatus
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == containerMetrics.Name {
			containerStatus = &pod.Status.ContainerStatuses[i]
			break
		}
	}

	// Extract CPU usage in millicores
	cpuQuantity := containerMetrics.Usage.Cpu()
	cpuUsage := cpuQuantity.MilliValue()

	// Extract memory usage in bytes
	memoryQuantity := containerMetrics.Usage.Memory()
	memoryUsage := memoryQuantity.Value()

	// Get resource requests and limits from the container spec
	cpuRequestMillis := int64(0)
	cpuLimitMillis := int64(0)
	memoryRequestBytes := int64(0)
	memoryLimitBytes := int64(0)

	if containerSpec.Resources.Requests != nil {
		if cpu := containerSpec.Resources.Requests.Cpu(); cpu != nil {
			cpuRequestMillis = cpu.MilliValue()
		}
		if memory := containerSpec.Resources.Requests.Memory(); memory != nil {
			memoryRequestBytes = memory.Value()
		}
	}

	if containerSpec.Resources.Limits != nil {
		if cpu := containerSpec.Resources.Limits.Cpu(); cpu != nil {
			cpuLimitMillis = cpu.MilliValue()
		}
		if memory := containerSpec.Resources.Limits.Memory(); memory != nil {
			memoryLimitBytes = memory.Value()
		}
	}

	// Extract restart count and last termination reason
	restartCount := int32(0)
	lastTerminationReason := ""
	if containerStatus != nil {
		restartCount = containerStatus.RestartCount
		if containerStatus.LastTerminationState.Terminated != nil {
			lastTerminationReason = containerStatus.LastTerminationState.Terminated.Reason
			// Detect OOM during container init: Kubernetes reports as "StartError"
			// with message containing "OOM-killed" when memory limit is too low
			if lastTerminationReason == ReasonStartError {
				msg := containerStatus.LastTerminationState.Terminated.Message
				if strings.Contains(strings.ToLower(msg), "oom") {
					lastTerminationReason = ReasonOOMKilled
				}
			}
		}
	}

	effectiveMemoryUsage := oomAdjustedMemoryUsage(
		memoryUsage, memoryLimitBytes, lastTerminationReason, containerStatus, time.Now(),
	)

	// Create resource data with both metrics and pod info
	containerKey := fmt.Sprintf("%s/%s/%s", pod.Namespace, pod.Name, containerMetrics.Name)

	// Single nodemon-cache lookup that supplies both the RSS value and the
	// cache/swap breakdown below, avoiding a duplicate map lookup + linear scan.
	mem := c.getContainerMemoryBreakdown(pod.Namespace, pod.Name, containerMetrics.Name)

	metricsSnapshot := &ContainerMetricsSnapshot{
		// Container identification
		ContainerName: containerMetrics.Name,
		PodName:       pod.Name,
		PodUID:        string(pod.UID),
		Namespace:     pod.Namespace,
		NodeName:      pod.Spec.NodeName,

		// CPU/Memory resource usage
		CpuUsageMillis:   cpuUsage,
		MemoryUsageBytes: effectiveMemoryUsage,
		MemoryRssBytes:   int64(mem.rss),

		// Runtime-aware cgroup counters (Plane 0), from the same single lookup.
		// Zero when the container is not in the nodemon cache or came from the
		// kubelet fallback; RuntimeCountersMissing marks those.
		CfsPeriods:             mem.cfsPeriods,
		CfsThrottledPeriods:    mem.cfsThrottledPeriods,
		CfsThrottledUsec:       mem.cfsThrottledUsec,
		MemoryEventsMax:        mem.memoryEventsMax,
		CpuPressureSomeUsec:    mem.cpuPressureSomeUsec,
		MemoryPressureSomeUsec: mem.memoryPressureSomeUsec,
		MemoryPressureFullUsec: mem.memoryPressureFullUsec,
		// A container with no cache entry, or one the kubelet fallback
		// supplied, has no counters: say so instead of sending zeros as data.
		RuntimeCountersMissing: !mem.found || mem.countersMissing,

		// Resource requests and limits
		CpuRequestMillis:   cpuRequestMillis,
		CpuLimitMillis:     cpuLimitMillis,
		MemoryRequestBytes: memoryRequestBytes,
		MemoryLimitBytes:   memoryLimitBytes,

		// Labels from the pod for correlation
		PodLabels: pod.Labels,

		// Container metadata for reference
		ContainerImage: containerSpec.Image,

		// Status info
		ContainerRunning:      containerStatus != nil && containerStatus.State.Running != nil,
		ContainerRestarts:     containerStatus != nil && containerStatus.RestartCount != 0,
		RestartCount:          int64(restartCount),
		LastTerminationReason: lastTerminationReason,
	}

	// Derive the memory cache/swap breakdown from the nodemon cache (looked up
	// once above). We derive from the TRUE kubelet UsageBytes (not
	// effectiveMemoryUsage, which is working-set-derived and OOM-adjusted), so the
	// inactive-cache split stays accurate. Containers not in the cache
	// (kubelet-fallback nodes) leave these at 0 here; that breakdown is
	// unavailable without the nodemon cAdvisor scrape.
	if mem.found {
		active, inactive := deriveMemoryCacheSplit(mem.workingSet, mem.usage, mem.cache)
		metricsSnapshot.MemoryCacheBytes = int64(mem.cache)
		metricsSnapshot.MemorySwapBytes = int64(mem.swap)
		metricsSnapshot.MemoryActiveCacheBytes = active
		metricsSnapshot.MemoryInactiveCacheBytes = inactive
	}

	// Resolve Top-Level Workload
	wKind, wName := c.resolveWorkload(pod)
	if wKind != "" && wName != "" {
		metricsSnapshot.WorkloadKind = wKind
		metricsSnapshot.WorkloadName = wName
	}

	// Add network metrics if available
	if len(networkMetrics) > 0 {
		metricsSnapshot.NetworkMetricsArePodLevel = true
		metricsSnapshot.PodContainerCount = len(pod.Spec.Containers)
		metricsSnapshot.NetworkReceiveBytes = networkMetrics["NetworkReceiveBytes"]
		metricsSnapshot.NetworkTransmitBytes = networkMetrics["NetworkTransmitBytes"]
		metricsSnapshot.NetworkReceivePackets = networkMetrics["NetworkReceivePackets"]
		metricsSnapshot.NetworkTransmitPackets = networkMetrics["NetworkTransmitPackets"]
		metricsSnapshot.NetworkReceiveErrors = networkMetrics["NetworkReceiveErrors"]
		metricsSnapshot.NetworkTransmitErrors = networkMetrics["NetworkTransmitErrors"]
		metricsSnapshot.NetworkReceiveDropped = networkMetrics["NetworkReceiveDropped"]
		metricsSnapshot.NetworkTransmitDropped = networkMetrics["NetworkTransmitDropped"]
	}

	// Add I/O metrics if available
	if len(ioMetrics) > 0 {
		metricsSnapshot.FsReadBytes = ioMetrics["FSReadBytes"]
		metricsSnapshot.FsWriteBytes = ioMetrics["FSWriteBytes"]
		metricsSnapshot.FsReads = ioMetrics["FSReads"]
		metricsSnapshot.FsWrites = ioMetrics["FSWrites"]
	}

	// Add CPU throttle fraction if available
	metricsSnapshot.CpuThrottledFraction = throttleFraction

	if len(gpuMetrics) > 0 {
		metricsSnapshot.GpuUsage = gpuMetrics["GPUUsage"]
		metricsSnapshot.GpuMetricsCount = gpuMetrics["GPUMetricsCount"]
		metricsSnapshot.GpuUtilizationPercentage = gpuMetrics["GPUUtilizationPercentage"]
		metricsSnapshot.GpuMemoryUsedMb = gpuMetrics["GPUMemoryUsedMb"]
		metricsSnapshot.GpuMemoryFreeMb = gpuMetrics["GPUMemoryFreeMb"]
		metricsSnapshot.GpuPowerUsageWatts = gpuMetrics["GPUPowerUsageWatts"]
		metricsSnapshot.GpuTemperatureCelsius = gpuMetrics["GPUTemperatureCelsius"]
		metricsSnapshot.GpuSMClockMHz = gpuMetrics["GPUSMClockMHz"]
		metricsSnapshot.GpuMemClockMHz = gpuMetrics["GPUMemClockMHz"]
		metricsSnapshot.GpuModels = gpuMetrics["GPUModels"]
		metricsSnapshot.GpuUUIDs = gpuMetrics["GPUUUIDs"]
		metricsSnapshot.GpuRequestCount = gpuMetrics["GPURequestCount"]
		metricsSnapshot.GpuLimitCount = gpuMetrics["GPULimitCount"]
		metricsSnapshot.GpuTotalMemoryMb = gpuMetrics["GPUTotalMemoryMb"]
		if individualGPUs, ok := gpuMetrics["IndividualGPUs"]; ok {
			individualJSON, err := json.Marshal(individualGPUs)
			if err != nil {
				c.logger.Error(err, "Failed to marshal individual GPU metrics",
					"error", err)
			} else {
				metricsSnapshot.IndividualGPUMetrics = string(individualJSON)
			}
		}
	}

	if len(jvmMetrics) > 0 {
		metricsSnapshot.JvmJavaVersion = strFromMap(jvmMetrics, "JavaVersion")
		metricsSnapshot.JvmHeapSizeBytes = i64FromMap(jvmMetrics, "HeapSizeBytes")
		metricsSnapshot.JvmHeapUsedBytes = i64FromMap(jvmMetrics, "HeapUsedBytes")
		metricsSnapshot.JvmHeapMaxSizeBytes = i64FromMap(jvmMetrics, "HeapMaxSizeBytes")
		metricsSnapshot.JvmFlagsExtractedJSON = strFromMap(jvmMetrics, "FlagsExtractedJSON")
		metricsSnapshot.JvmFlagSourcesJSON = strFromMap(jvmMetrics, "FlagSourcesJSON")
	}

	if len(runtimeProcesses) > 0 {
		metricsSnapshot.RuntimeProcesses = runtimeProcesses
	}

	// Send the resource usage data to the batch channel
	c.batchChan <- CollectedResource{
		ResourceType: ContainerResource,
		Object:       metricsSnapshot,
		Timestamp:    time.Now(),
		EventType:    EventTypeMetrics,
		Key:          containerKey,
	}
}

// buildPodMetricsFromNodemon fetches container metrics from nodemon and converts them
// into a PodMetricsList compatible with the metrics-server format. This allows the rest
// of collectAllContainerResources to work unchanged — CPU/memory come from nodemon's
// stats/summary data (usageNanoCores, workingSetBytes) instead of the metrics-server API.
// Pure and I/O-free: the caller fetches allMetrics once (via FetchAllContainerMetrics
// plus the kubelet fallback) and passes it here, instead of this function doing its own
// (previously redundant, see #9417) fetch.
func buildPodMetricsListFromContainerMetrics(allMetrics []UnifiedContainerMetric) *metricsv1beta1.PodMetricsList {
	// Group by pod
	podMap := make(map[string]*metricsv1beta1.PodMetrics)
	for _, m := range allMetrics {
		key := m.Namespace + "/" + m.Pod
		pm, exists := podMap[key]
		if !exists {
			pm = &metricsv1beta1.PodMetrics{
				ObjectMeta: metav1.ObjectMeta{
					Name:      m.Pod,
					Namespace: m.Namespace,
				},
			}
			podMap[key] = pm
		}

		// Convert nanocores to resource.Quantity (millicores)
		cpuMillis := int64(m.CPUUsageNanoCores / 1_000_000)
		cpuQuantity := *resource.NewMilliQuantity(cpuMillis, resource.DecimalSI)

		// Memory in bytes
		memQuantity := *resource.NewQuantity(int64(m.MemoryWorkingSet), resource.BinarySI)

		pm.Containers = append(pm.Containers, metricsv1beta1.ContainerMetrics{
			Name: m.Container,
			Usage: corev1.ResourceList{
				corev1.ResourceCPU:    cpuQuantity,
				corev1.ResourceMemory: memQuantity,
			},
		})
	}

	// Build the list
	result := &metricsv1beta1.PodMetricsList{}
	for _, pm := range podMap {
		result.Items = append(result.Items, *pm)
	}
	return result
}

// maxConcurrentKubeletFallbackFetches bounds how many kubelet Summary API
// calls (through the API-server node proxy) fallbackContainerMetrics runs at
// once. The fallback used to walk uncovered nodes one at a time, so a cluster
// where nodemon is unreachable on most nodes paid one proxy round trip per
// node, serially, on every collection cycle (up to the 15s
// defaultKubeletFallbackTimeout each). Matches maxConcurrentNodemonFetches:
// the API server, not the kubelets, takes this load, and 20 in-flight GETs is
// well inside its priority-and-fairness budget.
const maxConcurrentKubeletFallbackFetches = 20

// fallbackContainerMetrics scrapes the kubelet Summary API for any node that
// needs it, returning per-container CPU/memory metrics so those nodes are not
// metrics blind spots. A node needs fallback if:
//   - it has no running nodemon pod at all (not in CoveredNodes), OR
//   - it has a Running nodemon pod that failed to serve metrics (in nodemonFailedNodes)
//
// Nodes are fetched concurrently (at most maxConcurrentKubeletFallbackFetches
// at a time). Errors are logged per-node and skipped.
func (c *ContainerResourceCollector) fallbackContainerMetrics(ctx context.Context, nodemonFailedNodes map[string]struct{}) []UnifiedContainerMetric {
	if c.podInformer == nil {
		return nil
	}

	covered, err := c.nodemonClient.CoveredNodes(ctx)
	if err != nil {
		c.logger.V(1).Info("Could not determine nodemon coverage, skipping kubelet fallback", "error", err)
		return nil
	}

	// Remove nodes where nodemon was "covered" (Running) but actually failed to serve.
	// These need the kubelet fallback just like nodes with no nodemon pod.
	for node := range nodemonFailedNodes {
		delete(covered, node)
	}

	// Collect distinct node names that host pods but lack working nodemon coverage.
	uncovered := make(map[string]struct{})
	for _, obj := range c.podInformer.GetIndexer().List() {
		pod, ok := obj.(*corev1.Pod)
		if !ok || pod.Spec.NodeName == "" {
			continue
		}
		if !covered[pod.Spec.NodeName] {
			uncovered[pod.Spec.NodeName] = struct{}{}
		}
	}
	if len(uncovered) == 0 {
		return nil
	}

	nodes := make([]string, 0, len(uncovered))
	for node := range uncovered {
		nodes = append(nodes, node)
	}

	// One API-server node-proxy call per uncovered node, bounded-concurrent:
	// each goroutine writes only its own slot of perNode, so the results need
	// no lock and are flattened after Wait.
	perNode := make([][]UnifiedContainerMetric, len(nodes))
	var g errgroup.Group
	g.SetLimit(maxConcurrentKubeletFallbackFetches)
	for i, node := range nodes {
		g.Go(func() error {
			metrics, err := c.kubeletClient.FetchContainerMetricsByNode(ctx, node)
			if err != nil {
				c.logger.V(1).Info("Kubelet container-metrics fallback failed", "node", node, "error", err)
				return nil // one node's failure never drops the others
			}
			perNode[i] = metrics
			return nil
		})
	}
	_ = g.Wait()

	var fallback []UnifiedContainerMetric
	for _, metrics := range perNode {
		fallback = append(fallback, metrics...)
	}
	if len(fallback) > 0 {
		c.logger.V(1).Info("Kubelet fallback supplied container metrics",
			"nodesWithoutNodemon", len(uncovered), "containers", len(fallback))
	}
	return fallback
}

// indexContainerMetricsByPod builds a lookup map keyed by "namespace/podName" from a
// flat slice of UnifiedContainerMetric returned by nodemon.
func indexContainerMetricsByPod(metrics []UnifiedContainerMetric) map[string][]UnifiedContainerMetric {
	idx := make(map[string][]UnifiedContainerMetric, len(metrics))
	for _, m := range metrics {
		key := m.Namespace + "/" + m.Pod
		idx[key] = append(idx[key], m)
	}
	return idx
}

// collectPodNetworkMetrics returns pod-level network metrics from the
// pre-fetched nodemon container metrics cache.
func (c *ContainerResourceCollector) collectPodNetworkMetrics(
	_ context.Context,
	pod *corev1.Pod,
) map[string]float64 {
	metrics := map[string]float64{
		"NetworkReceiveBytes":    0,
		"NetworkTransmitBytes":   0,
		"NetworkReceivePackets":  0,
		"NetworkTransmitPackets": 0,
		"NetworkReceiveErrors":   0,
		"NetworkTransmitErrors":  0,
		"NetworkReceiveDropped":  0,
		"NetworkTransmitDropped": 0,
	}

	key := pod.Namespace + "/" + pod.Name
	containerMetrics, ok := c.nodemonContainerMetricsCache[key]
	if !ok || len(containerMetrics) == 0 {
		return metrics
	}

	// Network metrics are pod-level (shared network namespace). Pick the first
	// container's values since nodemon reports identical pod-level counters for each.
	//
	// NetworkRxBytes/TxBytes from stats/summary are CUMULATIVE totals.
	// The MPA proto expects bytes/sec (NetworkReceiveBytesPerSec), so we compute
	// per-second rates from successive samples using RateCalculator.
	// Packet/error/drop rates are already per-second from the cAdvisor scraper.
	m := containerMetrics[0]
	now := time.Now()
	podKey := pod.Namespace + "/" + pod.Name
	metrics["NetworkReceiveBytes"] = c.networkByteRates.Rate(podKey, "rx_bytes", float64(m.NetworkRxBytes), now)
	metrics["NetworkTransmitBytes"] = c.networkByteRates.Rate(podKey, "tx_bytes", float64(m.NetworkTxBytes), now)
	metrics["NetworkReceivePackets"] = m.NetworkRxPacketsPerSec
	metrics["NetworkTransmitPackets"] = m.NetworkTxPacketsPerSec
	metrics["NetworkReceiveErrors"] = m.NetworkRxErrorsPerSec
	metrics["NetworkTransmitErrors"] = m.NetworkTxErrorsPerSec
	metrics["NetworkReceiveDropped"] = m.NetworkRxDropsPerSec
	metrics["NetworkTransmitDropped"] = m.NetworkTxDropsPerSec

	return metrics
}

// collectContainerIOMetrics returns container-level disk I/O metrics from
// the pre-fetched nodemon cache.
func (c *ContainerResourceCollector) collectContainerIOMetrics(
	_ context.Context,
	pod *corev1.Pod,
	containerName string,
) map[string]float64 {
	metrics := map[string]float64{
		"FSReadBytes":  0,
		"FSWriteBytes": 0,
		"FSReads":      0,
		"FSWrites":     0,
	}

	key := pod.Namespace + "/" + pod.Name
	containerMetrics, ok := c.nodemonContainerMetricsCache[key]
	if !ok {
		return metrics
	}

	for _, m := range containerMetrics {
		if m.Container == containerName {
			metrics["FSReadBytes"] = m.DiskReadBytesPerSec
			metrics["FSWriteBytes"] = m.DiskWriteBytesPerSec
			metrics["FSReads"] = m.DiskReadOpsPerSec
			metrics["FSWrites"] = m.DiskWriteOpsPerSec
			return metrics
		}
	}

	return metrics
}

// collectContainerCPUThrottleMetrics returns the CPU throttle fraction from
// the pre-fetched nodemon cache for a specific container.
func (c *ContainerResourceCollector) collectContainerCPUThrottleMetrics(
	_ context.Context,
	pod *corev1.Pod,
	containerName string,
) float64 {
	key := pod.Namespace + "/" + pod.Name
	containerMetrics, ok := c.nodemonContainerMetricsCache[key]
	if !ok {
		return 0
	}

	for _, m := range containerMetrics {
		if m.Container == containerName {
			fraction := m.CPUThrottleFraction
			if fraction < 0 || math.IsNaN(fraction) {
				return 0
			}
			if fraction > 1 {
				return 1
			}
			return fraction
		}
	}

	return 0
}

// emitCPUThrottleEvent sends a CPU throttle event through the batch channel with 5-minute deduplication.
func (c *ContainerResourceCollector) emitCPUThrottleEvent(
	pod *corev1.Pod,
	containerMetrics metricsv1beta1.ContainerMetrics,
	throttleFraction float64,
) {
	dedupKey := fmt.Sprintf("%s/%s/%s", pod.Namespace, pod.Name, containerMetrics.Name)

	c.throttle.mu.Lock()
	if lastEmit, ok := c.throttle.lastEmitted[dedupKey]; ok && time.Since(lastEmit) < 5*time.Minute {
		c.throttle.mu.Unlock()
		return
	}
	c.throttle.lastEmitted[dedupKey] = time.Now()
	c.throttle.mu.Unlock()

	// Resolve workload info
	workloadKind, workloadName := c.resolveWorkload(pod)
	if workloadKind == "" {
		workloadKind = "Pod"
		workloadName = pod.Name
	}

	// Get CPU resources from container spec
	var cpuUsageMillis, cpuRequestMillis, cpuLimitMillis int64
	cpuUsageMillis = containerMetrics.Usage.Cpu().MilliValue()
	// Search init containers too so native/running sidecars resolve their CPU
	// requests/limits (see findContainerSpec).
	if cs := findContainerSpec(pod, containerMetrics.Name); cs != nil {
		if cs.Resources.Requests != nil {
			if cpu := cs.Resources.Requests.Cpu(); cpu != nil {
				cpuRequestMillis = cpu.MilliValue()
			}
		}
		if cs.Resources.Limits != nil {
			if cpu := cs.Resources.Limits.Cpu(); cpu != nil {
				cpuLimitMillis = cpu.MilliValue()
			}
		}
	}

	// Round timestamp to nearest minute for DB dedup
	now := time.Now()
	roundedTS := now.Truncate(time.Minute)

	c.batchChan <- CollectedResource{
		ResourceType: ContainerCPUThrottleEvent,
		Object: map[string]interface{}{
			"namespace":              pod.Namespace,
			"workload_name":          workloadName,
			"workload_kind":          workloadKind,
			"pod_name":               pod.Name,
			"container_name":         containerMetrics.Name,
			"cpu_usage_millicores":   cpuUsageMillis,
			"cpu_request_millicores": cpuRequestMillis,
			"cpu_limit_millicores":   cpuLimitMillis,
			"throttled_fraction":     throttleFraction,
			"timestamp":              roundedTS.Format(time.RFC3339Nano),
		},
		Timestamp: now,
		EventType: EventTypeAdd,
		Key:       fmt.Sprintf("cpu-throttle/%s/%s/%s", pod.Namespace, pod.Name, containerMetrics.Name),
	}
}

// isExcluded checks if a pod should be excluded from collection
func (c *ContainerResourceCollector) isExcluded(namespace, name string) bool {
	// Check if monitoring specific namespaces and this pod isn't in them
	if len(c.namespaces) > 0 && c.namespaces[0] != "" {
		found := false
		for _, ns := range c.namespaces {
			if ns == namespace {
				found = true
				break
			}
		}
		if !found {
			return true
		}
	}

	// Check if pod is specifically excluded
	c.mu.RLock()
	defer c.mu.RUnlock()

	key := types.NamespacedName{
		Namespace: namespace,
		Name:      name,
	}
	return c.excludedPods[key]
}

// Stop gracefully shuts down the container resource collector
func (c *ContainerResourceCollector) Stop() error {
	c.logger.Info("Stopping container resource collector")

	// 1. Stop the ticker
	if c.ticker != nil {
		c.ticker.Stop()
		c.logger.Info("Stopped container resource collector ticker")
	}

	// 2. Signal the informer factory and collection loop to stop by closing stopCh.
	select {
	case <-c.stopCh:
		c.logger.Info("Container resource collector stop channel already closed")
	default:
		close(c.stopCh)
		c.logger.Info("Closed container resource collector stop channel")
	}

	// 2b. Wait for collectResourcesLoop's goroutine to actually return
	// before closing batchChan below — see the comment on loopWG's field
	// declaration.
	c.loopWG.Wait()

	// No cycle runs past this point, so drop the coverage component: a
	// stopped collector must not leave its last verdict in the heartbeat.
	if c.healthManager != nil {
		c.healthManager.Deregister(health.ComponentNodemonCoverage)
	}

	// 3. Close the batchChan (input to the batcher).
	if c.batchChan != nil {
		close(c.batchChan)
		c.batchChan = nil
		c.logger.Info("Closed container resource collector batch input channel")
	}

	// 4. Stop the batcher (waits for completion).
	if c.batcher != nil {
		c.batcher.stop()
		c.logger.Info("Container resource collector batcher stopped")
	}
	// resourceChan is closed by the batcher's defer func.

	return nil
}

// GetResourceChannel returns the channel for collected resource batches
func (c *ContainerResourceCollector) GetResourceChannel() <-chan []CollectedResource {
	return c.resourceChan
}

// GetType returns the type of resource this collector handles
func (c *ContainerResourceCollector) GetType() string {
	return "container_resource"
}

// IsAvailable checks whether the collector can operate.
// Always returns true — nodemon pods are discovered dynamically and may not be
// ready at the instant IsAvailable is called during startup. The collection loop
// gracefully handles empty nodemon responses.
func (c *ContainerResourceCollector) IsAvailable(ctx context.Context) bool {
	return c.nodemonClient != nil
}

// AddResource is a no-op for container resource collector - we never sync individual containers
func (c *ContainerResourceCollector) AddResource(resource interface{}) error {
	// Container resources are collected automatically via metrics scraping, not via individual resource refresh
	return nil
}

// oomUsageProxyWindow bounds how long after an OOM kill (or the restart that
// followed it) the memory limit stands in for the container's measured usage.
// It spans many collection cycles, so the kill is still reported, but is far
// shorter than any recommendation cycle.
const oomUsageProxyWindow = 5 * time.Minute

// oomUsageProxyClockSkew is how far in the future a kubelet-reported timestamp
// may be and still count. The timestamps come from another node's clock; a
// larger skew would otherwise keep the proxy alive for as long as that clock
// runs ahead, which is the stuck signal the window exists to prevent.
const oomUsageProxyClockSkew = time.Minute

// oomAdjustedMemoryUsage returns the memory usage to report for a container.
//
// Right after an OOM kill, metrics-server measures the NEW container (e.g.
// 12MB), not the pre-OOM usage (~limit). Reporting that would let a consumer
// multiply the wrong base and recommend LESS memory than before, so the memory
// limit stands in for usage, consistent with BuildOOMSnapshot.
//
// That stand-in applies only while the kill is recent. LastTerminationState
// keeps saying OOMKilled until the container terminates again, which with
// in-place resize can be days, and a container that has run for that long is
// measured correctly. Substituting the limit for the whole time made usage
// track every new limit exactly, which control-plane OOM detection ("usage at
// >= 95% of the limit") read as a fresh OOM on every cycle: one prod pod was
// resized 164 MiB -> 31 GiB in 1.5x steps while its RSS stayed under 80 MiB.
func oomAdjustedMemoryUsage(
	usage, limit int64,
	lastTerminationReason string,
	status *corev1.ContainerStatus,
	now time.Time,
) int64 {
	if lastTerminationReason != ReasonOOMKilled || limit <= 0 || usage >= limit {
		return usage
	}
	// A StartError normalized to OOMKilled also lands here; either way the kill
	// time is FinishedAt. Without one there is no evidence the kill is recent.
	if status == nil || status.LastTerminationState.Terminated == nil {
		return usage
	}
	// Measure from the later of the kill and the current run's start. Under
	// CrashLoopBackOff the restart can come up to five minutes after the kill,
	// and the low post-restart reading the proxy hides only exists from then on.
	// An in-place resize does not restart the container, so neither moves.
	ref := status.LastTerminationState.Terminated.FinishedAt.Time
	if running := status.State.Running; running != nil && running.StartedAt.After(ref) {
		ref = running.StartedAt.Time
	}
	if ref.IsZero() {
		return usage
	}
	if age := now.Sub(ref); age > oomUsageProxyWindow || age < -oomUsageProxyClockSkew {
		return usage
	}
	return limit
}

// containerMemoryBreakdown holds the raw nodemon-sourced memory values needed to
// derive the active/inactive cache split, plus the RSS value. workingSet, usage,
// and rss come from the kubelet stats/summary API; cache and swap come from the
// cAdvisor scraper.
type containerMemoryBreakdown struct {
	workingSet uint64
	usage      uint64
	cache      uint64
	swap       uint64
	rss        uint64
	found      bool
	// countersMissing is true when the cache entry came from the kubelet
	// fallback, which carries no cgroup counters.
	countersMissing bool

	// Runtime-aware cgroup counters (Plane 0), carried on the same nodemon cache
	// entry so they ride the single lookup below rather than a second scan.
	cfsPeriods             int64
	cfsThrottledPeriods    int64
	cfsThrottledUsec       int64
	memoryEventsMax        int64
	cpuPressureSomeUsec    int64
	memoryPressureSomeUsec int64
	memoryPressureFullUsec int64
}

// getContainerMemoryBreakdown returns the memory working-set, true usage, cache,
// swap, and RSS for a container from the pre-fetched nodemon cache. found is false
// when the container is not in the cache. Kubelet-fallback containers are in the
// cache too (found is true), with countersMissing set because the Summary API has
// no cgroup counters.
func (c *ContainerResourceCollector) getContainerMemoryBreakdown(namespace, podName, containerName string) containerMemoryBreakdown {
	if c.nodemonContainerMetricsCache == nil {
		return containerMemoryBreakdown{}
	}
	key := namespace + "/" + podName
	containers, ok := c.nodemonContainerMetricsCache[key]
	if !ok {
		return containerMemoryBreakdown{}
	}
	for _, m := range containers {
		if m.Container == containerName {
			return containerMemoryBreakdown{
				workingSet:             m.MemoryWorkingSet,
				usage:                  m.MemoryUsageBytes,
				cache:                  m.MemoryCacheBytes,
				swap:                   m.MemorySwapBytes,
				rss:                    m.MemoryRSSBytes,
				found:                  true,
				countersMissing:        m.RuntimeCountersMissing,
				cfsPeriods:             m.CfsPeriods,
				cfsThrottledPeriods:    m.CfsThrottledPeriods,
				cfsThrottledUsec:       m.CfsThrottledUsec,
				memoryEventsMax:        m.MemoryEventsMax,
				cpuPressureSomeUsec:    m.CPUPressureSomeUsec,
				memoryPressureSomeUsec: m.MemoryPressureSomeUsec,
				memoryPressureFullUsec: m.MemoryPressureFullUsec,
			}
		}
	}
	return containerMemoryBreakdown{}
}

// deriveMemoryCacheSplit computes the active/inactive cache breakdown from the
// raw memory values. Both derivations clamp at 0 to guard against counter skew
// (working set can momentarily exceed usage; inactive can exceed cache).
//
//	inactive = max(0, usage - workingSet)   // both from kubelet summary → exact
//	active   = max(0, cache - inactive)     // cache from cAdvisor
func deriveMemoryCacheSplit(workingSet, usage, cache uint64) (active, inactive int64) {
	inactive = int64(usage) - int64(workingSet)
	if inactive < 0 {
		inactive = 0
	}
	active = int64(cache) - inactive
	if active < 0 {
		active = 0
	}
	return active, inactive
}

func isArgoWorkflow(ref *metav1.OwnerReference) bool {
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	return err == nil && ref.Kind == argoWorkflowKind && gv.Group == argoWorkflowsGroup
}

func isCursorWorkerDeployment(ref *metav1.OwnerReference) bool {
	if ref.Kind != workerDeploymentKind {
		return false
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	return err == nil && gv.Group == workerDeploymentGVR.Group
}

// isBatchGroup reports whether an owner reference names a kind of the core
// batch API group (Job, CronJob) rather than a same-named kind elsewhere.
func isBatchGroup(ref *metav1.OwnerReference) bool {
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	return err == nil && gv.Group == "batch"
}

func (c *ContainerResourceCollector) resolveWorkload(pod *corev1.Pod) (string, string) {
	controllerRef := metav1.GetControllerOf(pod)
	if controllerRef == nil {
		return "", ""
	}

	// Supported Top-Level Kinds
	preferredKinds := map[string]bool{
		"Rollout":     true, // Argo Rollouts
		"Deployment":  true,
		"StatefulSet": true,
		"DaemonSet":   true,
		"CronJob":     true,
	}

	// 1. Direct Owner Match (e.g. StatefulSet, DaemonSet, Job, CronJob)
	if preferredKinds[controllerRef.Kind] {
		return controllerRef.Kind, controllerRef.Name
	}

	// Cursor worker pools create pods directly. Temporal also has a
	// WorkerDeployment kind, so match the group too.
	if isCursorWorkerDeployment(controllerRef) {
		return workerDeploymentKind, controllerRef.Name
	}

	// A run of an Argo Workflow. The backend holds the runs, so it is the one to
	// name the CronWorkflow and the step.
	if isArgoWorkflow(controllerRef) {
		return argoWorkflowKind, controllerRef.Name
	}

	// 2. ReplicaSet Owner (Deployment or Rollout)
	if controllerRef.Kind == "ReplicaSet" {
		rs, err := c.rsLister.ReplicaSets(pod.Namespace).Get(controllerRef.Name)
		if err == nil {
			rsController := metav1.GetControllerOf(rs)
			if rsController != nil && preferredKinds[rsController.Kind] {
				return rsController.Kind, rsController.Name
			}
		}
		// Fallback to ReplicaSet if standalone
		return "ReplicaSet", controllerRef.Name
	}

	// 3. Job owned by a CronJob: the CronJob is the workload a rule targets.
	// A Job of its own stays unresolved, as before: its name is one run's.
	if name, ok := cronJobOfJobPod(c.jobLister, pod); ok {
		return kindCronJob, name
	}

	return "", ""
}

// cronJobOfJobPod returns the CronJob that controls the Job controlling pod,
// read from an owner-only Job cache (see newJobOwnerInformerFactory). ok is
// false for a pod no Job controls, a Job no CronJob controls, and a Job the
// cache does not hold. The Job is matched by UID as well as name, so neither a
// Job of another API group nor a later Job reusing the name claims the pod.
//
// It is the one rule for naming a CronJob run's pod after its CronJob from a
// cache: live metrics and the pod's health events both use it, so a CronJob's
// events land under the workload its metrics do.
func cronJobOfJobPod(jobs batchlisters.JobLister, pod *corev1.Pod) (string, bool) {
	controllerRef := metav1.GetControllerOf(pod)
	if jobs == nil || controllerRef == nil || controllerRef.Kind != kindJob || !isBatchGroup(controllerRef) {
		return "", false
	}
	job, err := jobs.Jobs(pod.Namespace).Get(controllerRef.Name)
	if err != nil || job.UID != controllerRef.UID {
		return "", false
	}
	jobController := metav1.GetControllerOf(job)
	if jobController == nil || jobController.Kind != kindCronJob || !isBatchGroup(jobController) {
		return "", false
	}
	return jobController.Name, true
}
