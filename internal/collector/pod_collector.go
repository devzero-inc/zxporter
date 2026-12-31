// internal/collector/pod_collector.go
package collector

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	gen "github.com/devzero-inc/zxporter/gen/api/v1"
	telemetry_logger "github.com/devzero-inc/zxporter/internal/logger"
	"github.com/devzero-inc/zxporter/internal/version"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	batchlisters "k8s.io/client-go/listers/batch/v1"
	"k8s.io/client-go/tools/cache"
)

// startupLifecycleKey uniquely identifies a container startup attempt.
type startupLifecycleKey struct {
	podUID        types.UID
	containerName string
	restartCount  int32
}

// startupLifecycleEntry tracks phase transition timestamps for a single container startup.
type startupLifecycleEntry struct {
	namespace     string
	workloadName  string
	workloadKind  string
	podName       string
	containerName string
	restartCount  int32
	isRestart     bool
	pendingAt     *time.Time
	creatingAt    *time.Time
	runningAt     *time.Time
	lastSeen      time.Time
}

const startupTrackerTTL = 30 * time.Minute

// PodCollector watches for pod events and collects pod data
type PodCollector struct {
	client          kubernetes.Interface
	informerFactory informers.SharedInformerFactory
	podInformer     cache.SharedIndexInformer
	// jobLister names a CronJob run's pod after its CronJob in the health
	// events the pod sends (see workloadInfo). Its cache holds only each Job's
	// name and owner references (see jobOwnerOnlyTransform).
	jobLister       batchlisters.JobLister
	jobInformer     cache.SharedIndexInformer
	batchChan       chan CollectedResource   // Channel for individual resources -> input to batcher
	resourceChan    chan []CollectedResource // Channel for batched resources -> output from batcher
	batcher         *ResourcesBatcher
	stopCh          chan struct{}
	namespaces      []string
	excludedPods    map[types.NamespacedName]bool
	logger          logr.Logger
	telemetryLogger telemetry_logger.Logger
	mu              sync.RWMutex

	// Startup lifecycle tracking
	startupTracker   map[startupLifecycleKey]*startupLifecycleEntry
	startupTrackerMu sync.Mutex

	// MPA stream publisher for direct OOM event delivery (bypasses combinedChannel).
	// Optional — nil when MPA server is not running.
	mpaPublisher MpaMetricsPublisher

	// OOM reconciler for cross-path deduplication. When set, the PodCollector
	// marks OOMs as seen so the periodic sweep doesn't re-publish them.
	oomReconciler OOMReconcilerMarker

	// observedKills holds, per pod, the kill ID of each container's OOM kill
	// the informer has shown, so the delete of a pod reports only a kill no
	// earlier event carried. Created on first use.
	observedKills   map[types.UID]map[string]string
	observedKillsMu sync.Mutex
}

// NewPodCollector creates a new collector for pod resources
func NewPodCollector(
	client kubernetes.Interface,
	namespaces []string,
	excludedPods []ExcludedPod,
	maxBatchSize int, // Added parameter
	maxBatchTime time.Duration, // Added parameter
	logger logr.Logger,
	telemetryLogger telemetry_logger.Logger,
) *PodCollector {
	// Convert excluded pods to a map for quicker lookups
	excludedPodsMap := make(map[types.NamespacedName]bool)
	for _, pod := range excludedPods {
		excludedPodsMap[types.NamespacedName{
			Namespace: pod.Namespace,
			Name:      pod.Name,
		}] = true
	}

	// Create channels
	batchChan := make(
		chan CollectedResource,
		500,
	) // Keep original buffer size for individual items
	resourceChan := make(chan []CollectedResource, 200) // Buffer for batches

	// Create the batcher, passing through the configurable parameters
	batcher := NewResourcesBatcher(
		maxBatchSize, // Use provided parameter
		maxBatchTime, // Use provided parameter
		batchChan,
		resourceChan,
		logger,
	)

	return &PodCollector{
		client:          client,
		batchChan:       batchChan,
		resourceChan:    resourceChan,
		batcher:         batcher,
		stopCh:          make(chan struct{}),
		namespaces:      namespaces,
		excludedPods:    excludedPodsMap,
		logger:          logger.WithName("pod-collector"),
		telemetryLogger: telemetryLogger,
		startupTracker:  make(map[startupLifecycleKey]*startupLifecycleEntry),
	}
}

// Start begins the pod collection process
func (c *PodCollector) Start(ctx context.Context) error {
	c.logger.Info("Starting pod collector", "namespaces", c.namespaces)

	// Create informer factory based on namespace configuration
	c.informerFactory = newInformerFactory(c.client, c.namespaces)

	// Create pod informer
	c.podInformer = c.informerFactory.Core().V1().Pods().Informer()

	// Job informer for CronJob resolution (see startJobCache).
	started := false
	stopJobs := c.startJobCache(ctx)
	defer func() {
		if !started {
			stopJobs()
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}

	// Add event handlers
	_, err := c.podInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			pod := obj.(*corev1.Pod)
			c.handlePodEvent(pod, EventTypeAdd)
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			oldPod := oldObj.(*corev1.Pod)
			newPod := newObj.(*corev1.Pod)
			c.handlePodUpdate(oldPod, newPod)
		},
		DeleteFunc: c.handlePodDelete,
	})
	if err != nil {
		if c.telemetryLogger != nil {
			c.telemetryLogger.Report(
				gen.LogLevel_LOG_LEVEL_ERROR,
				"PodCollector",
				"Failed to add event handler",
				err,
				map[string]string{
					"namespaces":       fmt.Sprintf("%v", c.namespaces),
					"zxporter_version": version.Get().String(),
				},
			)
		}
		return fmt.Errorf("failed to add event handler: %w", err)
	}

	// Start the informer factories
	c.informerFactory.Start(c.stopCh)

	// Wait for cache sync
	c.logger.Info("Waiting for informer caches to sync")
	if !cache.WaitForCacheSync(c.stopCh, c.podInformer.HasSynced) {
		if c.telemetryLogger != nil {
			c.telemetryLogger.Report(
				gen.LogLevel_LOG_LEVEL_ERROR,
				"PodCollector",
				"Timed out waiting for caches to sync",
				fmt.Errorf("cache sync timeout"),
				map[string]string{
					"namespaces":       fmt.Sprintf("%v", c.namespaces),
					"zxporter_version": version.Get().String(),
				},
			)
		}
		return fmt.Errorf("timed out waiting for caches to sync")
	}
	c.logger.Info("Informer caches synced successfully")

	// Start the batcher after the cache is synced
	c.logger.Info("Starting resources batcher for pods")
	c.batcher.start()
	started = true

	// Keep this goroutine alive until context cancellation or stop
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

// handlePodEvent processes pod add and delete events
func (c *PodCollector) handlePodEvent(pod *corev1.Pod, eventType EventType) {
	if c.isExcluded(pod) {
		return
	}

	// Send the raw pod object to the batch channel
	c.batchChan <- CollectedResource{
		ResourceType: Pod,
		Object:       pod, // Send the entire pod object as-is
		Timestamp:    time.Now(),
		EventType:    eventType,
		Key:          fmt.Sprintf("%s/%s", pod.Namespace, pod.Name),
	}

	// On ADD (initial sync), emit startup lifecycle snapshots for running containers.
	// This ensures lifecycle data is captured even if zxporter restarts.
	if eventType == EventTypeAdd {
		c.snapshotStartupLifecycles(pod)
		c.recordStartupOOMKills(pod)
	}
}

// recordStartupOOMKills handles the OOM kills a pod carries when the informer
// first sees it, typically at startup. A final kill that finished within
// oomFinalKillMaxAge (one that happened while zxporter was restarting) is
// sent to the backend once, so its OOM floor counts it; the reconciler sweep
// delivers it to the operator. Every other kill is not reported, since it may
// predate a zxporter restart. All of them are recorded, so a later update or
// delete of the pod does not report them again.
func (c *PodCollector) recordStartupOOMKills(pod *corev1.Pod) {
	now := time.Now()
	for _, kill := range podOOMKills(pod) {
		if !kill.final || isStaleFinalKill(kill, now, false) {
			continue
		}
		c.logger.Info("Container OOM killed before the pod was first seen",
			"namespace", pod.Namespace,
			"pod", pod.Name,
			"container", kill.status.Name,
			"initContainer", kill.init,
			"finishedAt", kill.terminated.FinishedAt.Time)
		c.emitContainerOOMEvent(pod, kill)
	}
	c.observeOOMKills(pod)
}

// handlePodDelete processes an informer delete: a pod, or the tombstone the
// informer hands over when it missed the delete itself. A final OOM kill the
// deleted pod's last state carries that no earlier event of the pod showed
// (the pod was deleted right after the kill, before an update carrying it
// arrived) is reported now.
func (c *PodCollector) handlePodDelete(obj interface{}) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	pod, ok := obj.(*corev1.Pod)
	if !ok || c.isExcluded(pod) {
		return
	}
	c.handlePodEvent(pod, EventTypeDelete)
	for _, kill := range c.unobservedOOMKills(pod) {
		// Only a final kill: a lastState kill would be tagged "restart" and
		// reach the MPA v1 emergency trigger, which never received kills
		// from a pod's delete.
		if !kill.final {
			continue
		}
		c.handleOOMKill(pod, kill)
	}
	c.observedKillsMu.Lock()
	delete(c.observedKills, pod.UID)
	c.observedKillsMu.Unlock()
}

// oomKillContainerKey names a container in observedKills; an init container
// may share a regular container's name.
func oomKillContainerKey(kill containerOOMKill) string {
	if kill.init {
		return "init/" + kill.status.Name
	}
	return kill.status.Name
}

// observeOOMKills records the OOM kills the pod's status carries as seen.
func (c *PodCollector) observeOOMKills(pod *corev1.Pod) {
	kills := podOOMKills(pod)
	c.observedKillsMu.Lock()
	defer c.observedKillsMu.Unlock()
	if len(kills) == 0 {
		delete(c.observedKills, pod.UID)
		return
	}
	if c.observedKills == nil {
		c.observedKills = make(map[types.UID]map[string]string)
	}
	seen := make(map[string]string, len(kills))
	for _, kill := range kills {
		seen[oomKillContainerKey(kill)] = oomKillID(kill)
	}
	c.observedKills[pod.UID] = seen
}

// unobservedOOMKills returns the OOM kills the pod's status carries that no
// earlier event of the pod showed.
func (c *PodCollector) unobservedOOMKills(pod *corev1.Pod) []containerOOMKill {
	c.observedKillsMu.Lock()
	seen := c.observedKills[pod.UID]
	c.observedKillsMu.Unlock()
	kills := podOOMKills(pod)
	unobserved := kills[:0]
	for _, kill := range kills {
		if id, ok := seen[oomKillContainerKey(kill)]; ok && id == oomKillID(kill) {
			continue
		}
		unobserved = append(unobserved, kill)
	}
	return unobserved
}

// handlePodUpdate processes pod update events with special handling for container status changes
func (c *PodCollector) handlePodUpdate(oldPod, newPod *corev1.Pod) {
	if c.isExcluded(newPod) {
		return
	}

	// Send the basic pod update
	c.handlePodEvent(newPod, EventTypeUpdate)

	// Check for container events like restarts and CrashLoopBackOff
	c.checkForContainerEvents(oldPod, newPod)

	// Report OOM kills the update reveals
	for _, kill := range newOOMKills(oldPod, newPod) {
		c.handleOOMKill(newPod, kill)
	}
	c.observeOOMKills(newPod)

	// Track startup lifecycle phase transitions
	c.trackStartupLifecycle(oldPod, newPod)
}

// checkForContainerEvents checks for container-specific events like restarts
// and CrashLoopBackOff. OOM kills are reported by handleOOMKill.
func (c *PodCollector) checkForContainerEvents(oldPod, newPod *corev1.Pod) {
	// Create maps of old container statuses for efficient lookup
	oldStatuses := make(map[string]corev1.ContainerStatus)
	for _, status := range oldPod.Status.ContainerStatuses {
		oldStatuses[status.Name] = status
	}

	// Check each container in the new pod
	for _, newStatus := range newPod.Status.ContainerStatuses {
		oldStatus, exists := oldStatuses[newStatus.Name]

		// Special events to look for:
		// 1. Container started (wasn't running before, is running now)
		// 2. Container stopped (was running before, isn't running now)
		// 3. Container restarted (restart count increased)

		// Check for container start
		if (!exists || oldStatus.State.Running == nil) && newStatus.State.Running != nil {
			c.sendContainerEvent(newPod, newStatus.Name, EventTypeContainerStarted, &newStatus)
		}

		// Check for container stop
		if (exists && oldStatus.State.Running != nil) && newStatus.State.Running == nil {
			c.sendContainerEvent(newPod, newStatus.Name, EventTypeContainerStopped, &newStatus)
		}

		// Check for container restart
		if exists && newStatus.RestartCount > oldStatus.RestartCount {
			c.sendContainerEvent(newPod, newStatus.Name, EventTypeContainerRestarted, &newStatus)
		}

		// Check for CrashLoopBackOff
		if newStatus.State.Waiting != nil && newStatus.State.Waiting.Reason == "CrashLoopBackOff" {
			// Only emit if this is a new CrashLoop state (wasn't in CrashLoop before)
			if !exists || oldStatus.State.Waiting == nil || oldStatus.State.Waiting.Reason != "CrashLoopBackOff" {
				c.emitContainerCrashLoopEvent(newPod, newStatus)
			}
		}
	}
}

// sendContainerEvent sends a container-specific event
func (c *PodCollector) sendContainerEvent(
	pod *corev1.Pod,
	containerName string,
	eventType EventType,
	status *corev1.ContainerStatus,
) {
	containerKey := fmt.Sprintf("%s/%s/%s", pod.Namespace, pod.Name, containerName)

	// Send the container event to the batch channel
	c.batchChan <- CollectedResource{
		ResourceType: Container, // Note: Still using Container type for these specific events
		Object: map[string]interface{}{
			"pod":           pod,           // The entire pod object
			"containerName": containerName, // The specific container name
			"status":        status,        // The container status
			"eventDetail":   eventType,     // The specific event type
		},
		Timestamp: time.Now(),
		EventType: eventType,
		Key:       containerKey,
	}
}

// isExcluded checks if a pod should be excluded from collection
func (c *PodCollector) isExcluded(pod *corev1.Pod) bool {
	// Check if monitoring specific namespaces and this pod isn't in them
	if len(c.namespaces) > 0 && c.namespaces[0] != "" {
		found := false
		for _, ns := range c.namespaces {
			if ns == pod.Namespace {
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
		Namespace: pod.Namespace,
		Name:      pod.Name,
	}
	return c.excludedPods[key]
}

// Stop gracefully shuts down the pod collector
func (c *PodCollector) Stop() error {
	c.logger.Info("Stopping pod collector")

	// 1. Signal the informer factory to stop by closing stopCh.
	select {
	case <-c.stopCh:
		c.logger.Info("Pod collector stop channel already closed")
	default:
		close(c.stopCh)
		c.logger.Info("Closed pod collector stop channel")
	}

	// 2. Close the batchChan (input to the batcher).
	if c.batchChan != nil {
		close(c.batchChan)
		c.batchChan = nil
		c.logger.Info("Closed pod collector batch input channel")
	}

	// 3. Stop the batcher (waits for completion).
	if c.batcher != nil {
		c.batcher.stop()
		c.logger.Info("Pod collector batcher stopped")
	}
	// resourceChan is closed by the batcher's defer func.

	c.observedKillsMu.Lock()
	c.observedKills = nil
	c.observedKillsMu.Unlock()

	return nil
}

// GetResourceChannel returns the channel for collected resource batches
func (c *PodCollector) GetResourceChannel() <-chan []CollectedResource {
	return c.resourceChan
}

// GetType returns the type of resource this collector handles
func (c *PodCollector) GetType() string {
	return "pod"
}

// IsAvailable checks if Pod resources can be accessed in the cluster
func (c *PodCollector) IsAvailable(ctx context.Context) bool {
	return true
}

// AddResource manually adds a pod resource to be processed by the collector
func (c *PodCollector) AddResource(resource interface{}) error {
	pod, ok := resource.(*corev1.Pod)
	if !ok {
		return fmt.Errorf("expected *corev1.Pod, got %T", resource)
	}

	c.handlePodEvent(pod, EventTypeAdd)
	return nil
}

// Labels the Deployment controller and Argo Rollouts put on the pods of the
// ReplicaSets they create. Each holds the hash the ReplicaSet's name ends in.
const (
	podTemplateHashLabel         = "pod-template-hash"
	rolloutsPodTemplateHashLabel = "rollouts-pod-template-hash"
)

// getWorkloadInfo extracts the top-level workload name and kind from a pod's owner references.
//
// A ReplicaSet's pod is named after the Deployment that created the ReplicaSet,
// read from the ReplicaSet's name with its "-<pod template hash>" suffix cut
// off. Only a pod carrying that hash in a pod template hash label is taken to
// have one: a ReplicaSet applied on its own, by hand or by a GitOps tool, has a
// name of its own, so its pod is named after the ReplicaSet itself. An Argo
// Rollout's pod is named as a Deployment too: resolveReplicaSetOwner and the
// backend correct it from the ReplicaSet's owner.
func getWorkloadInfo(pod *corev1.Pod) (name, kind string) {
	if len(pod.OwnerReferences) == 0 {
		return pod.Name, "Pod"
	}

	owner := pod.OwnerReferences[0]
	switch owner.Kind {
	case "ReplicaSet":
		if name, ok := templateHashOwnerName(pod, owner.Name); ok {
			return name, "Deployment"
		}
		return owner.Name, "ReplicaSet"
	case "StatefulSet":
		return owner.Name, "StatefulSet"
	case "DaemonSet":
		return owner.Name, "DaemonSet"
	case "Job":
		return owner.Name, "Job"
	default:
		return owner.Name, owner.Kind
	}
}

// templateHashOwnerName returns the ReplicaSet's name without the
// "-<pod template hash>" suffix its controller appended, when the pod carries
// that hash.
func templateHashOwnerName(pod *corev1.Pod, rsName string) (string, bool) {
	for _, label := range []string{podTemplateHashLabel, rolloutsPodTemplateHashLabel} {
		hash := pod.Labels[label]
		if hash == "" {
			continue
		}
		if name, ok := strings.CutSuffix(rsName, "-"+hash); ok && name != "" {
			return name, true
		}
	}
	return "", false
}

// jobCacheSyncTimeout bounds how long Start waits for the Job cache before it
// collects pods without it.
var jobCacheSyncTimeout = 30 * time.Second

// startJobCache starts the owner-only Job cache workloadInfo names a CronJob
// run's pod from, on its own factory so its transform applies to Jobs alone.
// It waits for the cache to sync, so the pods the initial list hands over (and
// the OOM kills they carry) are already named after their CronJob, but at most
// jobCacheSyncTimeout or until ctx is done: pod collection does not depend on
// it. Until the cache syncs, a CronJob run's events keep its Job's name, which
// the backend also resolves to the CronJob. The cache stops with the
// collector, when ctx is done, or when the returned function is called.
func (c *PodCollector) startJobCache(ctx context.Context) (stop func()) {
	jobFactory := newJobOwnerInformerFactory(c.client, c.namespaces)
	c.jobInformer = jobFactory.Batch().V1().Jobs().Informer()
	c.jobLister = jobFactory.Batch().V1().Jobs().Lister()

	jobStop := make(chan struct{})
	stop = sync.OnceFunc(func() { close(jobStop) })
	collectorStop := c.stopCh
	go func() {
		select {
		case <-ctx.Done():
		case <-collectorStop:
		case <-jobStop:
		}
		stop()
	}()
	jobFactory.Start(jobStop)

	syncCtx, cancel := context.WithTimeout(ctx, jobCacheSyncTimeout)
	defer cancel()
	if !cache.WaitForCacheSync(syncCtx.Done(), c.jobInformer.HasSynced) && ctx.Err() == nil {
		c.logger.Info("Job cache not synced yet, collecting pods without it; a CronJob run's events keep its Job's name until it syncs",
			"timeout", jobCacheSyncTimeout)
	}
	return stop
}

// workloadInfo is the workload a pod's health events (OOM kills, crash loops,
// startup lifecycles) are recorded under. A CronJob run's pod is named after
// its CronJob, as its live metrics are (see cronJobOfJobPod); every other pod
// keeps the name getWorkloadInfo gives it, a plain Job's included.
func (c *PodCollector) workloadInfo(pod *corev1.Pod) (name, kind string) {
	if name, ok := cronJobOfJobPod(c.jobLister, pod); ok {
		return name, kindCronJob
	}
	return getWorkloadInfo(pod)
}

// getContainerResources returns the memory request and limit of a regular or
// init container.
func getContainerResources(pod *corev1.Pod, containerName string) (requestBytes, limitBytes int64) {
	c := findContainerSpec(pod, containerName)
	if c == nil {
		return 0, 0
	}
	if req, ok := c.Resources.Requests[corev1.ResourceMemory]; ok {
		requestBytes = req.Value()
	}
	if lim, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
		limitBytes = lim.Value()
	}
	return requestBytes, limitBytes
}

// handleOOMKill reports one OOM kill: to telemetry, to the backend as a
// structured event, and to the operator over the MPA stream when it can resize
// the container.
//
// A final kill that finished too long ago is not reported (see
// oomFinalKillMaxAge).
func (c *PodCollector) handleOOMKill(pod *corev1.Pod, kill containerOOMKill) {
	status := kill.status
	if isStaleFinalKill(kill, time.Now(), true) {
		c.logger.V(1).Info("Not reporting a final OOM kill that finished too long ago",
			"namespace", pod.Namespace, "pod", pod.Name, "container", status.Name,
			"finishedAt", kill.terminated.FinishedAt.Time, "maxAge", oomFinalKillMaxAge)
		return
	}
	c.logger.Info("Container OOM killed",
		"namespace", pod.Namespace,
		"pod", pod.Name,
		"container", status.Name,
		"initContainer", kill.init,
		"final", kill.final,
		"restartCount", status.RestartCount)

	if c.telemetryLogger != nil {
		c.telemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_WARN,
			"PodCollector",
			"Container OOM killed",
			fmt.Errorf(
				"container %s in pod %s/%s was OOM killed",
				status.Name,
				pod.Namespace,
				pod.Name,
			),
			map[string]string{
				"namespace":         pod.Namespace,
				"pod":               pod.Name,
				"container":         status.Name,
				"restartCount":      fmt.Sprintf("%d", status.RestartCount),
				"exitCode":          fmt.Sprintf("%d", kill.terminated.ExitCode),
				"terminationReason": kill.terminated.Reason,
				"initContainer":     fmt.Sprintf("%t", kill.init),
				"final":             fmt.Sprintf("%t", kill.final),
				"zxporter_version":  version.Get().String(),
			},
		)
	}

	// Emit structured OOM event for direct path (backend)
	c.emitContainerOOMEvent(pod, kill)

	if !kill.sizable {
		return
	}
	// Publish OOM directly to MPA stream (operator) — bypasses lossy pipeline.
	// Off the informer goroutine: naming a CronJob's pod reads the API server.
	go c.publishOOMToMpaStream(pod, kill)
}

// emitContainerOOMEvent sends a structured OOM event through the batch channel.
func (c *PodCollector) emitContainerOOMEvent(pod *corev1.Pod, kill containerOOMKill) {
	status := kill.status
	workloadName, workloadKind := c.workloadInfo(pod)
	requestBytes, limitBytes := getContainerResources(pod, status.Name)

	exitCode := kill.terminated.ExitCode
	// Memory usage at OOM time is not directly available from status;
	// use the limit as an approximation (OOM means usage >= limit)
	usageBytes := limitBytes

	c.batchChan <- CollectedResource{
		ResourceType: ContainerOOMEvent,
		Object: map[string]interface{}{
			"namespace":            pod.Namespace,
			"workload_name":        workloadName,
			"workload_kind":        workloadKind,
			"pod_name":             pod.Name,
			"container_name":       status.Name,
			"memory_usage_bytes":   usageBytes,
			"memory_request_bytes": requestBytes,
			"memory_limit_bytes":   limitBytes,
			"restart_count":        status.RestartCount,
			"exit_code":            exitCode,
			"detection":            oomDetectionOf(kill),
			"timestamp":            oomEventTime(kill, time.Now()).Format(time.RFC3339Nano),
		},
		Timestamp: time.Now(),
		EventType: EventTypeAdd,
		Key:       fmt.Sprintf("oom/%s/%s/%s", pod.Namespace, pod.Name, status.Name),
	}
}

// oomEventTime is the time an OOM event is dated with. A final kill is dated
// by when the container finished, so the same kill reported again (by the
// next zxporter's startup, after this one already sent it) is the same row
// the backend stored before, and is counted once. A restart kill keeps the
// time it was seen, as the MPA v1 emergency trigger has always read it.
func oomEventTime(kill containerOOMKill, now time.Time) time.Time {
	if kill.final && !kill.terminated.FinishedAt.IsZero() {
		return kill.terminated.FinishedAt.Time
	}
	return now
}

// SetMpaPublisher sets the MPA stream publisher for direct OOM event delivery.
// Called by the controller after MPA server setup. Guarded by mu because the
// informer goroutine reads mpaPublisher concurrently in publishOOMToMpaStream.
func (c *PodCollector) SetMpaPublisher(publisher MpaMetricsPublisher) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mpaPublisher = publisher
}

// SetOOMReconciler sets the OOM reconciler for cross-path deduplication.
// Guarded by mu for the same reason as SetMpaPublisher.
func (c *PodCollector) SetOOMReconciler(reconciler OOMReconcilerMarker) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.oomReconciler = reconciler
}

// publishOOMToMpaStream sends an OOM event directly to the MPA gRPC stream,
// bypassing the combinedChannel pipeline that can silently drop events.
// This gives the dakr operator a real-time OOM signal (~1-2s latency).
//
// Naming a CronJob's pod reads its Job from the API server, so this runs off
// the informer goroutine (see handleOOMKill). When the read fails the kill is
// not marked seen, and the reconciler's sweep publishes it later.
func (c *PodCollector) publishOOMToMpaStream(pod *corev1.Pod, kill containerOOMKill) {
	status := kill.status
	// Snapshot the publisher and reconciler under the read lock so the
	// actual publish (which may block on the client channel) runs unlocked.
	c.mu.RLock()
	publisher := c.mpaPublisher
	reconciler := c.oomReconciler
	c.mu.RUnlock()

	if publisher == nil {
		return
	}

	snapshot, err := buildOperatorOOMSnapshot(context.Background(), c.client, pod, status)
	if err != nil {
		c.logger.Info("Cannot name the OOM-killed container's workload yet, leaving it to the OOM reconciler",
			"namespace", pod.Namespace, "pod", pod.Name, "container", status.Name, "error", err.Error())
		return
	}

	publisher.PublishMetrics(snapshot, time.Now())

	// Mark as seen in the reconciler so the periodic sweep doesn't re-publish
	if reconciler != nil {
		reconciler.MarkSeen(pod.Namespace, pod.Name, status.Name, oomKillID(kill))
	}

	c.logger.Info("OOM event published to MPA stream via direct path",
		"namespace", pod.Namespace,
		"pod", pod.Name,
		"container", status.Name,
		"restartCount", status.RestartCount,
		"memoryLimitBytes", snapshot.MemoryLimitBytes,
		"memoryRequestBytes", snapshot.MemoryRequestBytes,
		"workloadName", snapshot.WorkloadName,
		"workloadKind", snapshot.WorkloadKind)
}

// emitContainerCrashLoopEvent sends a structured CrashLoopBackOff event through the batch channel.
func (c *PodCollector) emitContainerCrashLoopEvent(pod *corev1.Pod, status corev1.ContainerStatus) {
	workloadName, workloadKind := c.workloadInfo(pod)

	var lastTerminationReason string
	var exitCode int32
	var isOOMRelated bool
	if status.LastTerminationState.Terminated != nil {
		lastTerminationReason = status.LastTerminationState.Terminated.Reason
		exitCode = status.LastTerminationState.Terminated.ExitCode
		isOOMRelated = lastTerminationReason == ReasonOOMKilled
	}

	c.logger.Info("Container CrashLoopBackOff detected",
		"namespace", pod.Namespace,
		"pod", pod.Name,
		"container", status.Name,
		"restartCount", status.RestartCount,
		"isOOMRelated", isOOMRelated)

	c.batchChan <- CollectedResource{
		ResourceType: ContainerCrashLoopEvent,
		Object: map[string]interface{}{
			"namespace":               pod.Namespace,
			"workload_name":           workloadName,
			"workload_kind":           workloadKind,
			"pod_name":                pod.Name,
			"container_name":          status.Name,
			"restart_count":           status.RestartCount,
			"last_termination_reason": lastTerminationReason,
			"exit_code":               exitCode,
			"is_oom_related":          isOOMRelated,
			"timestamp":               time.Now().Format(time.RFC3339Nano),
		},
		Timestamp: time.Now(),
		EventType: EventTypeAdd,
		Key:       fmt.Sprintf("crashloop/%s/%s/%s", pod.Namespace, pod.Name, status.Name),
	}
}

// trackStartupLifecycle tracks container startup phase transitions and emits lifecycle events.
func (c *PodCollector) trackStartupLifecycle(_, newPod *corev1.Pod) {
	now := time.Now()

	// Periodically clean up stale entries
	c.cleanupStartupTracker()

	for _, newStatus := range newPod.Status.ContainerStatuses {
		key := startupLifecycleKey{
			podUID:        newPod.UID,
			containerName: newStatus.Name,
			restartCount:  newStatus.RestartCount,
		}

		c.startupTrackerMu.Lock()
		entry, exists := c.startupTracker[key]

		if !exists {
			// If the container is already Running and Ready the first time we
			// observe it (no live tracker entry), we have no reliable data for
			// how long it actually took to start: either it existed before this
			// collector started watching it (snapshotStartupLifecycles already
			// handles that case once, using real historical condition
			// timestamps, during the initial informer cache sync) or a
			// previously tracked entry for this exact (pod, container,
			// restartCount) was already emitted and deleted, and this is an
			// unrelated, later status update re-discovering the same stable
			// container. Creating a fresh entry here would immediately match
			// the Ready branch below using now() as a stand-in for the real
			// ready time, fabricating an ever-growing, wrong duration that
			// gets worse the longer the container has actually been running.
			// Skip it rather than report data we can't trust.
			if newStatus.Ready && newStatus.State.Running != nil {
				c.startupTrackerMu.Unlock()
				continue
			}

			// New lifecycle entry — pod is in Pending or later phase
			workloadName, workloadKind := c.workloadInfo(newPod)
			entry = &startupLifecycleEntry{
				namespace:     newPod.Namespace,
				workloadName:  workloadName,
				workloadKind:  workloadKind,
				podName:       newPod.Name,
				containerName: newStatus.Name,
				restartCount:  newStatus.RestartCount,
				isRestart:     newStatus.RestartCount > 0,
				lastSeen:      now,
			}

			// Record pending time from pod condition
			for _, cond := range newPod.Status.Conditions {
				if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionTrue {
					t := cond.LastTransitionTime.Time
					entry.pendingAt = &t
					break
				}
			}

			c.startupTracker[key] = entry
		}

		entry.lastSeen = now

		// The entry may have been created before the Job cache held the pod's
		// Job: name it after its CronJob as soon as the cache can. A CronJob
		// already resolved is kept, even once the Job is gone.
		if entry.workloadKind == kindJob {
			entry.workloadName, entry.workloadKind = c.workloadInfo(newPod)
		}

		// Track ContainerCreating phase
		if newStatus.State.Waiting != nil && newStatus.State.Waiting.Reason == "ContainerCreating" &&
			entry.creatingAt == nil {
			entry.creatingAt = &now
		}

		// Track Running phase
		if newStatus.State.Running != nil && entry.runningAt == nil {
			t := newStatus.State.Running.StartedAt.Time
			if t.IsZero() {
				t = now
			}
			entry.runningAt = &t
		}

		// Track Ready phase — emit the lifecycle event
		if newStatus.Ready && entry.runningAt != nil {
			// Calculate durations
			var timeToRunningMs, timeToReadyMs *int64
			if entry.isRestart {
				// For restarts, pendingAt is the pod's original creation time (never resets),
				// so measure from runningAt to get the actual per-restart duration.
				if entry.runningAt != nil {
					ms := now.Sub(*entry.runningAt).Milliseconds()
					timeToReadyMs = &ms
				}
			} else {
				if entry.pendingAt != nil && entry.runningAt != nil {
					ms := entry.runningAt.Sub(*entry.pendingAt).Milliseconds()
					timeToRunningMs = &ms
				}
				if entry.pendingAt != nil {
					ms := now.Sub(*entry.pendingAt).Milliseconds()
					timeToReadyMs = &ms
				}
			}

			c.emitStartupLifecycleEvent(entry, &now, timeToRunningMs, timeToReadyMs)

			// Clean up the entry
			delete(c.startupTracker, key)
			c.startupTrackerMu.Unlock()
			continue
		}

		c.startupTrackerMu.Unlock()
	}
}

// emitStartupLifecycleEvent sends a completed startup lifecycle event through the batch channel.
func (c *PodCollector) emitStartupLifecycleEvent(
	entry *startupLifecycleEntry,
	readyAt *time.Time,
	timeToRunningMs, timeToReadyMs *int64,
) {
	payload := map[string]interface{}{
		"namespace":      entry.namespace,
		"workload_name":  entry.workloadName,
		"workload_kind":  entry.workloadKind,
		"pod_name":       entry.podName,
		"container_name": entry.containerName,
		"restart_count":  entry.restartCount,
		"is_restart":     entry.isRestart,
		"timestamp":      time.Now().Format(time.RFC3339Nano),
	}

	if entry.pendingAt != nil {
		payload["pending_at"] = entry.pendingAt.Format(time.RFC3339Nano)
	}
	if entry.creatingAt != nil {
		payload["container_creating_at"] = entry.creatingAt.Format(time.RFC3339Nano)
	}
	if entry.runningAt != nil {
		payload["running_at"] = entry.runningAt.Format(time.RFC3339Nano)
	}
	if readyAt != nil {
		payload["ready_at"] = readyAt.Format(time.RFC3339Nano)
	}
	if timeToRunningMs != nil {
		payload["time_to_running_ms"] = *timeToRunningMs
	}
	if timeToReadyMs != nil {
		payload["time_to_ready_ms"] = *timeToReadyMs
	}

	c.batchChan <- CollectedResource{
		ResourceType: ContainerStartupLifecycle,
		Object:       payload,
		Timestamp:    time.Now(),
		EventType:    EventTypeAdd,
		Key:          fmt.Sprintf("startup/%s/%s/%s/%d", entry.namespace, entry.podName, entry.containerName, entry.restartCount),
	}
}

// cleanupStartupTracker removes stale entries that never reached Ready state.
func (c *PodCollector) cleanupStartupTracker() {
	c.startupTrackerMu.Lock()
	defer c.startupTrackerMu.Unlock()

	now := time.Now()
	for key, entry := range c.startupTracker {
		if now.Sub(entry.lastSeen) > startupTrackerTTL {
			delete(c.startupTracker, key)
		}
	}
}

// snapshotStartupLifecycles reconstructs and emits startup lifecycle events from a pod's
// current status. Called during initial cache sync (ADD events) so that lifecycle data
// is captured for containers that started before zxporter was running. The DB upsert
// (ON CONFLICT DO NOTHING) ensures no duplicates if the event-driven path already captured it.
func (c *PodCollector) snapshotStartupLifecycles(pod *corev1.Pod) {
	// Only emit for pods that have started
	if pod.Status.StartTime == nil {
		return
	}

	// Find the Ready condition for ready_at timestamp
	var readyAt *time.Time
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.ContainersReady && cond.Status == corev1.ConditionTrue {
			t := cond.LastTransitionTime.Time
			if !t.IsZero() {
				readyAt = &t
			}
			break
		}
	}

	workloadName, workloadKind := c.workloadInfo(pod)
	pendingAt := pod.Status.StartTime.Time

	for _, cs := range pod.Status.ContainerStatuses {
		// Only snapshot containers that are running AND ready.
		// Non-ready containers are left for the event-driven path to capture,
		// avoiding partial records that would block the full record via DoNothing upsert.
		if cs.State.Running == nil || !cs.Ready || readyAt == nil {
			continue
		}

		runningAt := cs.State.Running.StartedAt.Time
		if runningAt.IsZero() {
			continue
		}

		entry := &startupLifecycleEntry{
			namespace:     pod.Namespace,
			workloadName:  workloadName,
			workloadKind:  workloadKind,
			podName:       pod.Name,
			containerName: cs.Name,
			restartCount:  cs.RestartCount,
			isRestart:     cs.RestartCount > 0,
			pendingAt:     &pendingAt,
			runningAt:     &runningAt,
		}

		var timeToRunningMs, timeToReadyMs *int64

		if entry.isRestart {
			// For restarts, pendingAt is the pod's original creation time (never resets),
			// so measure from runningAt to get the actual per-restart duration.
			ms := readyAt.Sub(runningAt).Milliseconds()
			if ms > 0 {
				timeToReadyMs = &ms
			}
		} else {
			runMs := runningAt.Sub(pendingAt).Milliseconds()
			if runMs > 0 {
				timeToRunningMs = &runMs
			}

			readyMs := readyAt.Sub(pendingAt).Milliseconds()
			if readyMs > 0 {
				timeToReadyMs = &readyMs
			}
		}

		c.emitStartupLifecycleEvent(entry, readyAt, timeToRunningMs, timeToReadyMs)
	}
}
