package collector

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sync/errgroup"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// UnifiedContainerMetric mirrors nodemon's ContainerMetricsResponse.
// Defined here to avoid a direct import dependency on the nodemon package.
type UnifiedContainerMetric struct {
	NodeName          string    `json:"node_name"`
	Namespace         string    `json:"namespace"`
	Pod               string    `json:"pod"`
	Container         string    `json:"container"`
	Timestamp         time.Time `json:"timestamp"`
	CPUUsageNanoCores uint64    `json:"cpu_usage_nanocores"`
	MemoryWorkingSet  uint64    `json:"memory_working_set_bytes"`
	MemoryUsageBytes  uint64    `json:"memory_usage_bytes"`
	MemoryRSSBytes    uint64    `json:"memory_rss_bytes"`
	NetworkRxBytes    uint64    `json:"network_rx_bytes"`
	NetworkTxBytes    uint64    `json:"network_tx_bytes"`
	// Memory cache/swap gauges from cAdvisor (memory_cache_bytes/memory_swap_bytes
	// arrive over the wire from nodemon). The active/inactive cache split is not
	// stored here — it is derived later in processContainerMetrics via
	// deriveMemoryCacheSplit from the working_set/usage/cache values above.
	MemoryCacheBytes uint64 `json:"memory_cache_bytes"`
	MemorySwapBytes  uint64 `json:"memory_swap_bytes"`
	// cAdvisor rates
	NetworkRxPacketsPerSec float64 `json:"network_rx_packets_per_sec"`
	NetworkTxPacketsPerSec float64 `json:"network_tx_packets_per_sec"`
	NetworkRxErrorsPerSec  float64 `json:"network_rx_errors_per_sec"`
	NetworkTxErrorsPerSec  float64 `json:"network_tx_errors_per_sec"`
	NetworkRxDropsPerSec   float64 `json:"network_rx_drops_per_sec"`
	NetworkTxDropsPerSec   float64 `json:"network_tx_drops_per_sec"`
	DiskReadBytesPerSec    float64 `json:"disk_read_bytes_per_sec"`
	DiskWriteBytesPerSec   float64 `json:"disk_write_bytes_per_sec"`
	DiskReadOpsPerSec      float64 `json:"disk_read_ops_per_sec"`
	DiskWriteOpsPerSec     float64 `json:"disk_write_ops_per_sec"`
	CPUThrottleFraction    float64 `json:"cpu_throttle_fraction"`
	// Runtime-aware cgroup signals (Plane 0), read directly from /sys/fs/cgroup by
	// nodemon. Cumulative Int64 kernel counters (window rate = last-first).
	CfsPeriods             int64 `json:"cfs_periods,omitempty"`
	CfsThrottledPeriods    int64 `json:"cfs_throttled_periods,omitempty"`
	CfsThrottledUsec       int64 `json:"cfs_throttled_usec,omitempty"`
	MemoryEventsMax        int64 `json:"memory_events_max,omitempty"`
	CPUPressureSomeUsec    int64 `json:"cpu_pressure_some_usec,omitempty"`
	MemoryPressureSomeUsec int64 `json:"memory_pressure_some_usec,omitempty"`
	MemoryPressureFullUsec int64 `json:"memory_pressure_full_usec,omitempty"`
	// RuntimeCountersMissing marks a metric that never had the cgroup counters
	// above: the kubelet Summary-API fallback sets it, because the kubelet
	// reports no CFS, PSI or memory.events data. Never on the nodemon wire.
	RuntimeCountersMissing bool `json:"-"`
	// GPU (optional)
	GPUUtilization   float64 `json:"gpu_utilization,omitempty"`
	GPUMemoryUsedMiB float64 `json:"gpu_memory_used_mib,omitempty"`
	GPUMemoryFreeMiB float64 `json:"gpu_memory_free_mib,omitempty"`
	GPUPowerWatts    float64 `json:"gpu_power_watts,omitempty"`
	GPUTemperature   float64 `json:"gpu_temperature_celsius,omitempty"`
}

// UnifiedNodeMetric mirrors nodemon's NodeMetricsResponse.
// Defined here to avoid a direct import dependency on the nodemon package.
type UnifiedNodeMetric struct {
	NodeName               string    `json:"node_name"`
	Timestamp              time.Time `json:"timestamp"`
	CPUUsageNanoCores      uint64    `json:"cpu_usage_nanocores"`
	MemoryWorkingSet       uint64    `json:"memory_working_set_bytes"`
	NetworkRxBytesPerSec   float64   `json:"network_rx_bytes_per_sec"`
	NetworkTxBytesPerSec   float64   `json:"network_tx_bytes_per_sec"`
	NetworkRxPacketsPerSec float64   `json:"network_rx_packets_per_sec"`
	NetworkTxPacketsPerSec float64   `json:"network_tx_packets_per_sec"`
	NetworkRxErrorsPerSec  float64   `json:"network_rx_errors_per_sec"`
	NetworkTxErrorsPerSec  float64   `json:"network_tx_errors_per_sec"`
	NetworkRxDropsPerSec   float64   `json:"network_rx_drops_per_sec"`
	NetworkTxDropsPerSec   float64   `json:"network_tx_drops_per_sec"`
	DiskReadBytesPerSec    float64   `json:"disk_read_bytes_per_sec"`
	DiskWriteBytesPerSec   float64   `json:"disk_write_bytes_per_sec"`
	DiskReadOpsPerSec      float64   `json:"disk_read_ops_per_sec"`
	DiskWriteOpsPerSec     float64   `json:"disk_write_ops_per_sec"`
	// Filesystem occupancy gauges. Mirrors nodemon.NodeMetricsResponse; see
	// ImagefsSharedDevice there for why imagefs and nodefs must not be summed.
	NodefsUsedBytes       uint64 `json:"nodefs_used_bytes,omitempty"`
	NodefsCapacityBytes   uint64 `json:"nodefs_capacity_bytes,omitempty"`
	NodefsAvailableBytes  uint64 `json:"nodefs_available_bytes,omitempty"`
	NodefsInodesUsed      uint64 `json:"nodefs_inodes_used,omitempty"`
	NodefsInodesTotal     uint64 `json:"nodefs_inodes_total,omitempty"`
	ImagefsUsedBytes      uint64 `json:"imagefs_used_bytes,omitempty"`
	ImagefsCapacityBytes  uint64 `json:"imagefs_capacity_bytes,omitempty"`
	ImagefsAvailableBytes uint64 `json:"imagefs_available_bytes,omitempty"`
	ImagefsSharedDevice   bool   `json:"imagefs_shared_device,omitempty"`
}

// UnifiedPVCMetric mirrors nodemon's PVCMetricsResponse.
// Defined here to avoid a direct import dependency on the nodemon package.
type UnifiedPVCMetric struct {
	Namespace      string `json:"namespace"`
	Pod            string `json:"pod"`
	PVCName        string `json:"pvc_name"`
	UsedBytes      uint64 `json:"used_bytes"`
	CapacityBytes  uint64 `json:"capacity_bytes"`
	AvailableBytes uint64 `json:"available_bytes"`
}

// NodemonMetric represents a single GPU metric entry returned by the nodemon.
// This mirrors nodemon.GPUMetricResponse but is defined here to avoid a direct import
// dependency on the nodemon package (which is a separate binary).
type NodemonMetric struct {
	NodeName      string `json:"node_name"`
	ModelName     string `json:"model_name"`
	Device        string `json:"device"`
	DeviceID      string `json:"device_id"`
	DeviceUUID    string `json:"device_uuid"`
	MIGProfile    string `json:"mig_profile,omitempty"`
	MIGInstanceID string `json:"mig_instance_id,omitempty"`

	Pod          string `json:"pod"`
	Container    string `json:"container"`
	Namespace    string `json:"namespace"`
	WorkloadName string `json:"workload_name,omitempty"`
	WorkloadKind string `json:"workload_kind,omitempty"`

	SMActive             float64 `json:"sm_active"`
	SMOccupancy          float64 `json:"sm_occupancy"`
	TensorActive         float64 `json:"tensor_active"`
	DRAMActive           float64 `json:"dram_active"`
	PCIeTXBytes          float64 `json:"pcie_tx_bytes"`
	PCIeRXBytes          float64 `json:"pcie_rx_bytes"`
	NVLinkTXBytes        float64 `json:"nvlink_tx_bytes"`
	NVLinkRXBytes        float64 `json:"nvlink_rx_bytes"`
	GraphicsEngineActive float64 `json:"graphics_engine_active"`
	FramebufferTotal     float64 `json:"framebuffer_total"`
	FramebufferUsed      float64 `json:"framebuffer_used"`
	FramebufferFree      float64 `json:"framebuffer_free"`
	PCIeLinkGen          float64 `json:"pcie_link_gen"`
	PCIeLinkWidth        float64 `json:"pcie_link_width"`
	Temperature          float64 `json:"temperature"`
	MemoryTemperature    float64 `json:"memory_temperature"`
	PowerUsage           float64 `json:"power_usage"`
	GPUUtilization       float64 `json:"gpu_utilization"`
	IntPipeActive        float64 `json:"int_pipe_active"`
	FP16PipeActive       float64 `json:"fp16_pipe_active"`
	FP32PipeActive       float64 `json:"fp32_pipe_active"`
	FP64PipeActive       float64 `json:"fp64_pipe_active"`
	ClocksEventReasons   float64 `json:"clocks_event_reasons"`
	XIDErrors            float64 `json:"xid_errors"`
	PowerViolation       float64 `json:"power_violation"`
	ThermalViolation     float64 `json:"thermal_violation"`
	SMClock              float64 `json:"sm_clock"`
	MemClock             float64 `json:"mem_clock"`

	Timestamp time.Time `json:"timestamp"`
}

// gpuContainerKey uniquely identifies a container for GPU metric lookup.
type gpuContainerKey struct {
	Pod       string
	Container string
	Namespace string
}

const (
	// defaultNamespace is the fallback namespace when POD_NAMESPACE is not set.
	defaultNamespace = "devzero-system"
	// Well-known label used by the zxporter-nodemon DaemonSet helm chart.
	nodemonLabelSelector = "app.kubernetes.io/name=zxporter-nodemon"
	// Default HTTP port for the nodemon.
	nodemonDefaultPort = 6061
	// How long to cache the node→podIP mapping before re-discovering.
	nodemonCacheTTL = 30 * time.Second
	// defaultNodemonRequestTimeout is used when NewNodemonClient is given a
	// non-positive timeout — preserves prior behavior for callers that
	// don't (yet) expose this as configurable (see NodeCollectorConfig for
	// the one that does).
	defaultNodemonRequestTimeout = 15 * time.Second
	// maxConcurrentNodemonFetches bounds how many nodemon pods are queried
	// in parallel per FetchAll* call. These methods used to loop over every
	// discovered node serially, one blocking HTTP call at a time — see
	// https://github.com/devzero-inc/services/issues/9417, the same class
	// of bug NodeCollector had (issues/9410). Not yet exposed as a
	// CollectionPolicy-configurable knob (unlike NodeCollector's
	// MaxConcurrentNodeCollections) since this single constant now serves
	// multiple collectors (ContainerResourceCollector, PVCMetricsCollector)
	// — a shared knob is a reasonable follow-up once this fix has had time
	// to prove out in practice.
	maxConcurrentNodemonFetches = 20
	// nodemonConnectTimeout bounds only the TCP connect to a nodemon pod,
	// separately from the whole-request timeout. A pod that cannot be reached
	// at all (a network policy, a pod security group, or a CNI rule dropping
	// cross-node pod traffic) never answers the SYN, so without this bound
	// each attempt waits out the full request timeout. On a 186-node EKS
	// cluster where only the local node's nodemon was reachable, ~184
	// unreachable pods x 15s / maxConcurrentNodemonFetches (20) stretched
	// every collection cycle to ~140s before the kubelet fallback even
	// started. Inside one cluster a reachable pod connects in milliseconds,
	// so 2s is generous; slow-but-reachable large nodes are still bounded
	// by the request timeout, not this.
	nodemonConnectTimeout = 2 * time.Second
	// nodemonIdleConnTimeout keeps one cycle's connections open into the
	// next (collection runs roughly every 60s), so steady-state cycles reuse
	// them instead of re-dialing every pod.
	nodemonIdleConnTimeout = 90 * time.Second
)

// nodemonNodeFetchResult is one node's outcome from a bounded-concurrency
// fan-out fetch across all discovered nodemon pods.
type nodemonNodeFetchResult[T any] struct {
	nodeName string
	podIP    string
	// route is the route that answered; empty when no route reached nodemon.
	route nodemonRoute
	value T
	err   error
}

// fetchAllNodesConcurrently fans out fetch across every node in nodeToIP with
// bounded concurrency (maxConcurrentNodemonFetches), returning one result per
// node (order matches no particular sequence). This is the shared
// parallelization point for every NodemonClient.FetchAll* method — each used
// to loop over nodeToIP serially, one blocking HTTP call at a time (see
// maxConcurrentNodemonFetches' doc comment). Each node is fetched through
// fetchFromNode, so a node whose pod IP is unreachable is retried through the
// API-server proxy and only fails when both routes do. Per-node
// success/failure is left to the caller to interpret and log, since each
// FetchAll* method's failure semantics differ slightly (e.g.
// FetchAllContainerMetrics tracks failed nodes for the kubelet fallback;
// FetchAllRuntimeMetrics treats a 404 as "feature disabled", not a
// failure).
func fetchAllNodesConcurrently[T any](
	ctx context.Context,
	c *NodemonClient,
	nodeToIP map[string]string,
	fetch func(ctx context.Context, ep nodemonEndpoint) (T, error),
) []nodemonNodeFetchResult[T] {
	targets := c.targets(nodeToIP)

	results := make([]nodemonNodeFetchResult[T], len(targets))
	var g errgroup.Group
	g.SetLimit(maxConcurrentNodemonFetches)
	for i := range targets {
		i := i
		g.Go(func() error {
			value, route, err := fetchFromNode(ctx, c, targets[i], fetch)
			results[i] = nodemonNodeFetchResult[T]{
				nodeName: targets[i].nodeName, podIP: targets[i].podIP,
				route: route, value: value, err: err,
			}
			return nil // per-node failures are for the caller to interpret, never abort the fan-out
		})
	}
	_ = g.Wait()

	proxied := 0
	for _, r := range results {
		if r.route == nodemonRouteProxy {
			proxied++
		}
	}
	c.logProxiedCount(proxied, len(results))
	return results
}

// targets pairs each discovered node's pod IP with its pod name.
func (c *NodemonClient) targets(nodeToIP map[string]string) []nodemonTarget {
	c.mu.RLock()
	nodeToPod := c.nodeToPod
	c.mu.RUnlock()
	targets := make([]nodemonTarget, 0, len(nodeToIP))
	for node, ip := range nodeToIP {
		targets = append(targets, nodemonTarget{nodeName: node, podIP: ip, podName: nodeToPod[node]})
	}
	return targets
}

// target returns nodeName's nodemon pod, or false when none was discovered.
func (c *NodemonClient) target(nodeToIP map[string]string, nodeName string) (nodemonTarget, bool) {
	ip, ok := nodeToIP[nodeName]
	if !ok {
		return nodemonTarget{}, false
	}
	c.mu.RLock()
	podName := c.nodeToPod[nodeName]
	c.mu.RUnlock()
	return nodemonTarget{nodeName: nodeName, podIP: ip, podName: podName}, true
}

// logProxiedCount logs, when it changes, how many nodes a sweep reached only
// through the API-server proxy: the sign that pod-IP traffic from zxporter to
// nodemon is blocked.
func (c *NodemonClient) logProxiedCount(proxied, total int) {
	c.mu.Lock()
	previous := c.lastProxiedCount
	c.lastProxiedCount = proxied
	c.mu.Unlock()
	if proxied == previous {
		return
	}
	c.log.Info("Nodes whose nodemon pod is reached through the API-server proxy changed",
		"proxied", proxied, "previous", previous, "nodes", total)
}

// NodemonClient auto-discovers zxporter-nodemon DaemonSet pods and
// routes metrics requests to the correct pod based on node name.
// Discovery is cached with a TTL to handle new nodes and pod restarts.
type NodemonClient struct {
	k8sClient  kubernetes.Interface
	namespace  string
	port       int
	httpClient *http.Client
	log        logr.Logger

	// proxy reaches nodemon pods through the API server when their pod IP is
	// unreachable; nil leaves only the direct route.
	proxy *nodemonProxy
	// routes remembers which route last worked for each node.
	routes nodemonRoutes

	// cached discovery
	mu            sync.RWMutex
	nodeToIP      map[string]string // nodeName → podIP
	nodeToPod     map[string]string // nodeName → pod name, for the API-server proxy
	lastRefreshed time.Time

	// state tracking
	lastKnownCount   int  // last known number of nodemon pods
	stateLogged      bool // whether we've logged the initial state
	lastProxiedCount int  // nodes the last fan-out reached only through the proxy
}

// NewNodemonClient creates a client that auto-discovers nodemon pods
// in the given namespace using well-known labels. requestTimeout bounds
// each HTTP call to a nodemon pod; a non-positive value falls back to
// defaultNodemonRequestTimeout.
func NewNodemonClient(
	k8sClient kubernetes.Interface,
	namespace string,
	log logr.Logger,
	requestTimeout time.Duration,
) *NodemonClient {
	if requestTimeout <= 0 {
		requestTimeout = defaultNodemonRequestTimeout
	}
	return &NodemonClient{
		k8sClient:  k8sClient,
		namespace:  namespace,
		port:       nodemonDefaultPort,
		httpClient: newNodemonHTTPClient(requestTimeout),
		log:        log.WithName("nodemon-client"),
		proxy:      newNodemonProxy(k8sClient, namespace, requestTimeout),
	}
}

// newNodemonHTTPClient builds the client used for every nodemon pod call:
// requestTimeout bounds the whole exchange, nodemonConnectTimeout bounds the
// TCP connect so an unreachable pod fails fast. It starts from
// http.DefaultTransport's settings (proxy from environment, keep-alives,
// HTTP/2 attempt) and lifts the default 100-connection idle pool cap, which
// is smaller than one cycle's fan-out on a large cluster: every node is its
// own host, so MaxIdleConnsPerHost bounds the pool per pod instead.
func newNodemonHTTPClient(requestTimeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{
		Timeout:   nodemonConnectTimeout,
		KeepAlive: 30 * time.Second,
	}).DialContext
	transport.MaxIdleConns = 0 // no total cap; see MaxIdleConnsPerHost
	transport.MaxIdleConnsPerHost = 2
	transport.IdleConnTimeout = nodemonIdleConnTimeout
	return &http.Client{
		Timeout:   requestTimeout,
		Transport: transport,
	}
}

// refreshCache re-discovers nodemon pods if the cache has expired.
func (c *NodemonClient) refreshCache(ctx context.Context) (map[string]string, error) {
	c.mu.RLock()
	if time.Since(c.lastRefreshed) < nodemonCacheTTL && c.nodeToIP != nil {
		cached := c.nodeToIP
		c.mu.RUnlock()
		return cached, nil
	}
	c.mu.RUnlock()

	// Cache expired — re-discover
	pods, err := c.k8sClient.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: nodemonLabelSelector,
		FieldSelector: "status.phase=Running",
	})
	if err != nil {
		return nil, fmt.Errorf("listing nodemon pods: %w", err)
	}

	nodeToIP := make(map[string]string)
	nodeToPod := make(map[string]string)
	for _, pod := range pods.Items {
		if pod.Status.PodIP != "" && pod.Spec.NodeName != "" {
			nodeToIP[pod.Spec.NodeName] = pod.Status.PodIP
			nodeToPod[pod.Spec.NodeName] = pod.Name
		}
	}

	currentCount := len(nodeToIP)

	c.mu.Lock()
	c.nodeToIP = nodeToIP
	c.nodeToPod = nodeToPod
	c.lastRefreshed = time.Now()
	previousCount := c.lastKnownCount
	wasLogged := c.stateLogged
	c.lastKnownCount = currentCount
	c.stateLogged = true
	c.mu.Unlock()

	// Only log when state changes or on first discovery
	if !wasLogged {
		if currentCount > 0 {
			c.log.Info("nodemon pods discovered", "nodesWithGPU", currentCount)
		} else {
			c.log.Info("No nodemon pods found, will use Prometheus for GPU metrics")
		}
	} else if currentCount != previousCount {
		if previousCount == 0 && currentCount > 0 {
			c.log.Info("nodemon pods now available", "nodesWithGPU", currentCount)
		} else if previousCount > 0 && currentCount == 0 {
			c.log.Info("nodemon pods no longer available, falling back to Prometheus")
		} else {
			// Count changed but still > 0
			c.log.Info("nodemon pod count changed", "previous", previousCount, "current", currentCount)
		}
	}
	// If state hasn't changed, don't log anything (reduces noise)

	return nodeToIP, nil
}

// CoveredNodes returns the set of node names that currently have a running
// nodemon pod. Used to determine which nodes need the kubelet Summary-API
// fallback for metrics coverage.
func (c *NodemonClient) CoveredNodes(ctx context.Context) (map[string]bool, error) {
	nodeToIP, err := c.refreshCache(ctx)
	if err != nil {
		return nil, err
	}
	covered := make(map[string]bool, len(nodeToIP))
	for node := range nodeToIP {
		covered[node] = true
	}
	return covered, nil
}

// HasExporters returns true if any nodemon pods were discovered.
func (c *NodemonClient) HasExporters(ctx context.Context) bool {
	m, err := c.refreshCache(ctx)
	if err != nil {
		return false
	}
	return len(m) > 0
}

// FetchMetricsByNode fetches GPU metrics from the exporter pod running on the given node.
// Returns nil if no exporter is running on that node (expected for non-GPU nodes).
func (c *NodemonClient) FetchMetricsByNode(
	ctx context.Context,
	nodeName string,
) ([]NodemonMetric, error) {
	nodeToIP, err := c.refreshCache(ctx)
	if err != nil {
		return nil, err
	}

	target, ok := c.target(nodeToIP, nodeName)
	if !ok {
		return nil, nil
	}

	metrics, _, err := fetchFromNode(ctx, c, target, c.fetchMetrics)
	return metrics, err
}

// fetchMetrics fetches GPU metrics from a single nodemon pod's /container/metrics endpoint.
func (c *NodemonClient) fetchMetrics(
	ctx context.Context,
	ep nodemonEndpoint,
) ([]NodemonMetric, error) {
	resp, err := c.get(ctx, ep, "/container/metrics")
	if err != nil {
		return nil, fmt.Errorf("HTTP request to nodemon failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("nodemon returned status %d", resp.StatusCode)
	}

	const maxResponseBytes = 16 << 20 // 16MiB safety cap
	var metrics []NodemonMetric
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&metrics); err != nil {
		return nil, fmt.Errorf("decoding nodemon response: %w", err)
	}

	return metrics, nil
}

// fetchContainerMetrics fetches from a single nodemon pod's /v2/container/metrics endpoint.
func (c *NodemonClient) fetchContainerMetrics(
	ctx context.Context,
	ep nodemonEndpoint,
) ([]UnifiedContainerMetric, error) {
	resp, err := c.get(ctx, ep, "/v2/container/metrics")
	if err != nil {
		return nil, fmt.Errorf("HTTP request to nodemon failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("nodemon returned status %d", resp.StatusCode)
	}

	var metrics []UnifiedContainerMetric
	if err := json.NewDecoder(resp.Body).Decode(&metrics); err != nil {
		return nil, fmt.Errorf("decoding nodemon response: %w", err)
	}

	return metrics, nil
}

// FetchAllContainerMetrics fetches container metrics from all discovered nodemon pods,
// merging the results into a single slice.
// FetchAllContainerMetrics fetches container metrics from all running nodemon pods.
// It returns the collected metrics and a set of node names where the nodemon pod was
// Running but the HTTP fetch failed (e.g. readiness probe failing, internal crash).
// These "failed nodes" should be fed into the kubelet fallback so they don't become
// metrics blind spots.
func (c *NodemonClient) FetchAllContainerMetrics(ctx context.Context) ([]UnifiedContainerMetric, map[string]struct{}, error) {
	nodeToIP, err := c.refreshCache(ctx)
	if err != nil {
		return nil, nil, err
	}
	if len(nodeToIP) == 0 {
		return nil, nil, nil
	}

	results := fetchAllNodesConcurrently(ctx, c, nodeToIP, c.fetchContainerMetrics)

	var allMetrics []UnifiedContainerMetric
	failedNodes := make(map[string]struct{})
	for _, r := range results {
		if r.err != nil {
			c.log.Error(
				r.err,
				"Failed to fetch container metrics from nodemon pod",
				"node", r.nodeName,
				"podIP", r.podIP,
			)
			failedNodes[r.nodeName] = struct{}{}
			continue
		}
		allMetrics = append(allMetrics, r.value...)
	}

	return allMetrics, failedNodes, nil
}

// fetchNodeMetrics fetches from a single nodemon pod's /node/metrics endpoint.
func (c *NodemonClient) fetchNodeMetrics(
	ctx context.Context,
	ep nodemonEndpoint,
) (*UnifiedNodeMetric, error) {
	resp, err := c.get(ctx, ep, "/node/metrics")
	if err != nil {
		return nil, fmt.Errorf("HTTP request to nodemon failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("nodemon returned status %d", resp.StatusCode)
	}

	var metric UnifiedNodeMetric
	if err := json.NewDecoder(resp.Body).Decode(&metric); err != nil {
		return nil, fmt.Errorf("decoding nodemon response: %w", err)
	}

	return &metric, nil
}

// FetchNodeMetricsByNode fetches node metrics from the nodemon pod running on the given node.
// Returns nil if no nodemon pod is running on that node.
func (c *NodemonClient) FetchNodeMetricsByNode(
	ctx context.Context,
	nodeName string,
) (*UnifiedNodeMetric, error) {
	nodeToIP, err := c.refreshCache(ctx)
	if err != nil {
		return nil, err
	}

	target, ok := c.target(nodeToIP, nodeName)
	if !ok {
		return nil, nil
	}

	metric, _, err := fetchFromNode(ctx, c, target, c.fetchNodeMetrics)
	return metric, err
}

// fetchPVCMetrics fetches from a single nodemon pod's /pvc/metrics endpoint.
func (c *NodemonClient) fetchPVCMetrics(
	ctx context.Context,
	ep nodemonEndpoint,
) ([]UnifiedPVCMetric, error) {
	resp, err := c.get(ctx, ep, "/pvc/metrics")
	if err != nil {
		return nil, fmt.Errorf("HTTP request to nodemon failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("nodemon returned status %d", resp.StatusCode)
	}

	var metrics []UnifiedPVCMetric
	if err := json.NewDecoder(resp.Body).Decode(&metrics); err != nil {
		return nil, fmt.Errorf("decoding nodemon response: %w", err)
	}

	return metrics, nil
}

// FetchAllPVCMetrics fetches PVC metrics from all discovered nodemon pods,
// merging the results into a single slice. The second result holds the nodes
// that did not answer; the PVCs they mount may be missing from the first.
func (c *NodemonClient) FetchAllPVCMetrics(ctx context.Context) ([]UnifiedPVCMetric, map[string]struct{}, error) {
	nodeToIP, err := c.refreshCache(ctx)
	if err != nil {
		return nil, nil, err
	}
	if len(nodeToIP) == 0 {
		return nil, nil, nil
	}

	results := fetchAllNodesConcurrently(ctx, c, nodeToIP, c.fetchPVCMetrics)

	var allMetrics []UnifiedPVCMetric
	failedNodes := make(map[string]struct{})
	for _, r := range results {
		if r.err != nil {
			c.log.Error(
				r.err,
				"Failed to fetch PVC metrics from nodemon pod",
				"node", r.nodeName,
				"podIP", r.podIP,
			)
			failedNodes[r.nodeName] = struct{}{}
			continue
		}
		allMetrics = append(allMetrics, r.value...)
	}

	return allMetrics, failedNodes, nil
}

// IndexByContainer indexes GPU metrics by (pod, container, namespace) for O(1) lookup.
// Multiple GPUs for the same container are grouped together.
func IndexByContainer(metrics []NodemonMetric) map[gpuContainerKey][]NodemonMetric {
	index := make(map[gpuContainerKey][]NodemonMetric)
	for _, m := range metrics {
		key := gpuContainerKey{
			Pod:       m.Pod,
			Container: m.Container,
			Namespace: m.Namespace,
		}
		index[key] = append(index[key], m)
	}
	return index
}

// ContainerGPUMetricsFromNodemon converts nodemon metrics for a container into
// the map[string]interface{} format expected by processContainerMetrics.
func ContainerGPUMetricsFromNodemon(
	gpuMetrics []NodemonMetric,
	gpuRequestCount, gpuLimitCount int64,
) map[string]interface{} {
	if len(gpuMetrics) == 0 {
		return make(map[string]interface{})
	}

	metrics := make(map[string]interface{})
	gpuCount := float64(len(gpuMetrics))
	metrics["GPUMetricsCount"] = gpuCount

	// Aggregate metrics
	var totalUtil, totalMemUsed, totalMemFree, totalPower float64
	var totalTemp, totalSMClock, totalMemClock float64

	gpuUUIDSet := make(map[string]bool)
	gpuModels := make(map[string]int)
	individualGPUs := make([]map[string]interface{}, 0, len(gpuMetrics))

	for _, gm := range gpuMetrics {
		totalUtil += gm.GPUUtilization
		totalMemUsed += gm.FramebufferUsed
		totalMemFree += gm.FramebufferFree
		totalPower += gm.PowerUsage
		totalTemp += gm.Temperature
		totalSMClock += gm.SMClock
		totalMemClock += gm.MemClock

		if gm.DeviceUUID != "" {
			gpuUUIDSet[gm.DeviceUUID] = true
		}
		if gm.ModelName != "" {
			gpuModels[gm.ModelName]++
		}

		totalMem := gm.FramebufferUsed + gm.FramebufferFree
		memUtilPct := 0.0
		if totalMem > 0 {
			memUtilPct = (gm.FramebufferUsed / totalMem) * 100
		}

		individualGPUs = append(individualGPUs, map[string]interface{}{
			"UUID":                        gm.DeviceUUID,
			"ModelName":                   gm.ModelName,
			"DeviceIndex":                 gm.Device,
			"MIGProfile":                  gm.MIGProfile,
			"MIGInstanceID":               gm.MIGInstanceID,
			"Utilization":                 gm.GPUUtilization,
			"MemoryUsed":                  gm.FramebufferUsed,
			"MemoryFree":                  gm.FramebufferFree,
			"TotalMemory":                 totalMem,
			"MemoryUtilizationPercentage": memUtilPct,
			"PowerUsage":                  gm.PowerUsage,
			"Temperature":                 gm.Temperature,
			"SMClock":                     gm.SMClock,
			"MemClock":                    gm.MemClock,
		})
	}

	avgUtil := totalUtil / gpuCount
	avgTemp := totalTemp / gpuCount
	avgSMClock := totalSMClock / gpuCount
	avgMemClock := totalMemClock / gpuCount

	metrics["GPUUtilizationPercentage"] = avgUtil
	metrics["GPUMemoryUsedMb"] = totalMemUsed
	metrics["GPUMemoryFreeMb"] = totalMemFree
	metrics["GPUTotalMemoryMb"] = totalMemUsed + totalMemFree
	metrics["GPUPowerUsageWatts"] = totalPower
	metrics["GPUTemperatureCelsius"] = avgTemp
	metrics["GPUSMClockMHz"] = avgSMClock
	metrics["GPUMemClockMHz"] = avgMemClock
	metrics["GPUUsage"] = totalUtil / 100.0

	gpuUUIDs := make([]string, 0, len(gpuUUIDSet))
	for uuid := range gpuUUIDSet {
		gpuUUIDs = append(gpuUUIDs, uuid)
	}
	modelSummary := make([]string, 0, len(gpuModels))
	for model, count := range gpuModels {
		modelSummary = append(modelSummary, fmt.Sprintf("%dx %s", count, model))
	}

	metrics["GPUModels"] = modelSummary
	metrics["GPUUUIDs"] = gpuUUIDs
	metrics["IndividualGPUs"] = individualGPUs
	metrics["GPURequestCount"] = gpuRequestCount
	metrics["GPULimitCount"] = gpuLimitCount

	return metrics
}

// NodeGPUMetricsFromNodemon converts nodemon metrics for a node into
// the map[string]interface{} format expected by the node collector.
//
// See nodemon.SummarizeNodeGPU for why physical GPU count (deduped by
// DeviceUUID) and instance count (raw row count) are tracked separately, and
// why MIG-instance rows are excluded from the utilization average — this is
// the legacy fallback path used when a nodemon doesn't support the composite
// snapshot endpoint, so it must apply the same MIG accounting.
func NodeGPUMetricsFromNodemon(gpuMetrics []NodemonMetric) map[string]interface{} {
	if len(gpuMetrics) == 0 {
		return make(map[string]interface{})
	}

	metrics := make(map[string]interface{})
	gpuInstanceCount := float64(len(gpuMetrics))

	var totalMemUsed, totalMemFree, totalPower float64
	var totalTemp, maxTemp, totalMemTemp, maxMemTemp float64
	var totalTensor, totalDram float64
	var totalPCIeTx, totalPCIeRx float64
	var totalGraphics float64

	gpuUUIDSet := make(map[string]bool)
	gpuModels := make(map[string]int)
	var migInstances []gpuMigInstance

	var totalUtil, maxUtil float64
	var utilSamples float64

	for i, gm := range gpuMetrics {
		if gm.MIGInstanceID == "" {
			if utilSamples == 0 || gm.GPUUtilization > maxUtil {
				maxUtil = gm.GPUUtilization
			}
			totalUtil += gm.GPUUtilization
			utilSamples++
		}

		totalMemUsed += gm.FramebufferUsed
		totalMemFree += gm.FramebufferFree
		totalPower += gm.PowerUsage

		totalTemp += gm.Temperature
		if i == 0 || gm.Temperature > maxTemp {
			maxTemp = gm.Temperature
		}

		totalMemTemp += gm.MemoryTemperature
		if i == 0 || gm.MemoryTemperature > maxMemTemp {
			maxMemTemp = gm.MemoryTemperature
		}

		totalTensor += gm.TensorActive
		totalDram += gm.DRAMActive
		totalPCIeTx += gm.PCIeTXBytes
		totalPCIeRx += gm.PCIeRXBytes
		totalGraphics += gm.GraphicsEngineActive

		if gm.DeviceUUID != "" {
			gpuUUIDSet[gm.DeviceUUID] = true
		}
		if gm.ModelName != "" {
			gpuModels[gm.ModelName]++
		}

		if gm.MIGInstanceID != "" {
			migInstances = append(migInstances, gpuMigInstance{
				DeviceUUID:           gm.DeviceUUID,
				DeviceID:             gm.DeviceID,
				MIGProfile:           gm.MIGProfile,
				MIGInstanceID:        gm.MIGInstanceID,
				ModelName:            gm.ModelName,
				TensorActive:         gm.TensorActive,
				DRAMActive:           gm.DRAMActive,
				GraphicsEngineActive: gm.GraphicsEngineActive,
				FramebufferUsed:      gm.FramebufferUsed,
				FramebufferTotal:     gm.FramebufferUsed + gm.FramebufferFree,
			})
		}
	}

	if utilSamples == 0 {
		for i, gm := range gpuMetrics {
			if i == 0 || gm.GPUUtilization > maxUtil {
				maxUtil = gm.GPUUtilization
			}
			totalUtil += gm.GPUUtilization
		}
		utilSamples = gpuInstanceCount
	}

	physicalGPUs := make(map[string]bool)
	gpuCount := float64(0)
	for _, gm := range gpuMetrics {
		if gm.DeviceUUID == "" {
			gpuCount++
			continue
		}
		if !physicalGPUs[gm.DeviceUUID] {
			physicalGPUs[gm.DeviceUUID] = true
			gpuCount++
		}
	}

	// Unlike GPU_UTIL, DCGM's profiling metrics (the DCGM_FI_PROF_* family —
	// tensor/DRAM/graphics-engine-active, temperature) ARE reported per MIG
	// instance with real values, not omitted: confirmed against real
	// captured DCGM output for a MIG-partitioned GPU (run-ai/fake-gpu-operator
	// design/samples/<2.9/mig/metrics/*.ini), where DCGM_FI_PROF_PIPE_TENSOR_ACTIVE,
	// DCGM_FI_PROF_DRAM_ACTIVE, and DCGM_FI_PROF_GR_ENGINE_ACTIVE all carry
	// distinct non-zero values per GPU_I_ID. So dividing by gpuInstanceCount
	// (all rows) here is correct and not subject to the same dilution this
	// fix addresses for GPUUtilizationAvg above.
	metrics["GPUCount"] = gpuCount
	metrics["GPUInstanceCount"] = gpuInstanceCount
	metrics["GPUUtilizationAvg"] = totalUtil / utilSamples
	metrics["GPUUtilizationMax"] = maxUtil
	metrics["GPUMemoryUsedTotal"] = totalMemUsed
	metrics["GPUMemoryFreeTotal"] = totalMemFree
	metrics["GPUMemoryTotalMb"] = totalMemUsed + totalMemFree
	metrics["GPUPowerUsageTotal"] = totalPower
	metrics["GPUTemperatureAvg"] = totalTemp / gpuInstanceCount
	metrics["GPUTemperatureMax"] = maxTemp
	metrics["GPUMemoryTemperatureAvg"] = totalMemTemp / gpuInstanceCount
	metrics["GPUMemoryTemperatureMax"] = maxMemTemp
	metrics["GPUTensorUtilizationAvg"] = totalTensor / gpuInstanceCount
	metrics["GPUDramUtilizationAvg"] = totalDram / gpuInstanceCount
	metrics["GPUPCIeTxBytesTotal"] = totalPCIeTx
	metrics["GPUPCIeRxBytesTotal"] = totalPCIeRx
	metrics["GPUGraphicsUtilizationAvg"] = totalGraphics / gpuInstanceCount
	metrics["GPUUsage"] = totalUtil / 100.0

	gpuUUIDs := make([]string, 0, len(gpuUUIDSet))
	for uuid := range gpuUUIDSet {
		gpuUUIDs = append(gpuUUIDs, uuid)
	}
	modelSummary := make([]string, 0, len(gpuModels))
	for model, count := range gpuModels {
		modelSummary = append(modelSummary, fmt.Sprintf("%dx %s", count, model))
	}

	metrics["GPUModels"] = modelSummary
	metrics["GPUUUIDs"] = gpuUUIDs
	metrics["GPUMigInstances"] = migInstances

	return metrics
}

// compareKeysNumeric is the set of keys to compare numerically between exporter and Prometheus.
var compareKeysNumeric = []string{
	"GPUMetricsCount",
	"GPUUtilizationPercentage",
	"GPUMemoryUsedMb",
	"GPUMemoryFreeMb",
	"GPUTotalMemoryMb",
	"GPUPowerUsageWatts",
	"GPUTemperatureCelsius",
	"GPUSMClockMHz",
	"GPUMemClockMHz",
	"GPUUsage",
	// Node-level keys
	"GPUCount",
	"GPUUtilizationAvg",
	"GPUUtilizationMax",
	"GPUMemoryUsedTotal",
	"GPUMemoryFreeTotal",
	"GPUMemoryTotalMb",
	"GPUPowerUsageTotal",
	"GPUTemperatureAvg",
	"GPUTemperatureMax",
	"GPUMemoryTemperatureAvg",
	"GPUMemoryTemperatureMax",
	"GPUTensorUtilizationAvg",
	"GPUDramUtilizationAvg",
	"GPUPCIeTxBytesTotal",
	"GPUPCIeRxBytesTotal",
	"GPUGraphicsUtilizationAvg",
}

// CompareGPUMetrics compares GPU metrics from the exporter and Prometheus, logging any diffs.
// tolerance is the relative difference threshold (0.05 = 5%). Keys present in only one source
// are also logged. The exporter result is always used as the primary source; this is purely
// for observability.
func CompareGPUMetrics(
	log logr.Logger,
	label string,
	exporterMetrics, prometheusMetrics map[string]interface{},
) {
	if len(exporterMetrics) == 0 && len(prometheusMetrics) == 0 {
		return
	}

	const tolerance = 0.05 // 5% relative diff

	var matchedKeys []string
	var diffCount, onlyExpCount, onlyPromCount int

	for _, key := range compareKeysNumeric {
		expVal, expOk := toFloat64(exporterMetrics[key])
		promVal, promOk := toFloat64(prometheusMetrics[key])

		if !expOk && !promOk {
			continue // key absent from both
		}

		if expOk && !promOk {
			// Skip zero-valued exporter-only keys — these are DCGM profiling counters
			// that are not enabled, so they're noise.
			if expVal == 0 {
				continue
			}
			log.Info("[GPU-COMPARE] key only in exporter",
				"label", label, "key", key, "exporter", expVal)
			onlyExpCount++
			continue
		}
		if !expOk && promOk {
			if promVal == 0 {
				continue
			}
			log.Info("[GPU-COMPARE] key only in prometheus",
				"label", label, "key", key, "prometheus", promVal)
			onlyPromCount++
			continue
		}

		// Both present — compare with tolerance
		if !withinTolerance(expVal, promVal, tolerance) {
			log.Info("[GPU-COMPARE] metric diff",
				"label", label,
				"key", key,
				"exporter", expVal,
				"prometheus", promVal,
				"diffPercent", relativeDiffPct(expVal, promVal))
			diffCount++
		} else {
			matchedKeys = append(matchedKeys, key)
		}
	}

	// Always log a summary so user can see what matched
	log.Info("[GPU-COMPARE] summary",
		"label", label,
		"matched", len(matchedKeys),
		"diffs", diffCount,
		"onlyInExporter", onlyExpCount,
		"onlyInPrometheus", onlyPromCount,
		"matchedKeys", matchedKeys)
}

func toFloat64(v interface{}) (float64, bool) {
	if v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	default:
		return 0, false
	}
}

func withinTolerance(a, b, tol float64) bool {
	if a == b {
		return true
	}
	denom := math.Max(math.Abs(a), math.Abs(b))
	if denom == 0 {
		return true
	}
	return math.Abs(a-b)/denom <= tol
}

func relativeDiffPct(a, b float64) float64 {
	denom := math.Max(math.Abs(a), math.Abs(b))
	if denom == 0 {
		return 0
	}
	return math.Abs(a-b) / denom * 100
}
