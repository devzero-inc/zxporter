package collector

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	gen "github.com/devzero-inc/zxporter/gen/api/v1"
	telemetry_logger "github.com/devzero-inc/zxporter/internal/logger"
	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
)

const (
	argoWorkflowsGroup = "argoproj.io"
	cronWorkflowKind   = "CronWorkflow"
	argoWorkflowKind   = "Workflow"
)

// argoWorkflowsGVRs are the Argo Workflows kinds collected. A CronWorkflow
// controls Workflows (its runs) and a Workflow controls its steps' pods, so the
// runs are what links a pod to the CronWorkflow.
var argoWorkflowsGVRs = map[ResourceType]schema.GroupVersionResource{
	CronWorkflow: {Group: argoWorkflowsGroup, Version: "v1alpha1", Resource: "cronworkflows"},
	ArgoWorkflow: {Group: argoWorkflowsGroup, Version: "v1alpha1", Resource: "workflows"},
}

// ArgoWorkflowsCollector watches one Argo Workflows kind: CronWorkflow, or
// Workflow reduced to what links its pods to the CronWorkflow.
type ArgoWorkflowsCollector struct {
	resourceType    ResourceType
	dynamicClient   dynamic.Interface
	batchChan       chan CollectedResource
	resourceChan    chan []CollectedResource
	batcher         *ResourcesBatcher
	stopCh          chan struct{}
	informers       map[string]cache.SharedIndexInformer
	informerStopChs map[string]chan struct{}
	namespaces      []string
	excluded        map[types.NamespacedName]bool
	logger          logr.Logger
	telemetryLogger telemetry_logger.Logger

	// mu guards the informer maps and stopped; senders hold the read lock,
	// Stop takes the write lock before closing batchChan.
	mu       sync.RWMutex
	stopped  bool
	stopOnce sync.Once
}

// NewCronWorkflowCollector creates a collector for Argo CronWorkflows.
func NewCronWorkflowCollector(
	dynamicClient dynamic.Interface,
	namespaces []string,
	excludedCronWorkflows []ExcludedCronWorkflow,
	maxBatchSize int,
	maxBatchTime time.Duration,
	logger logr.Logger,
	telemetryLogger telemetry_logger.Logger,
) *ArgoWorkflowsCollector {
	return newArgoWorkflowsCollector(CronWorkflow, dynamicClient, namespaces, excludedCronWorkflows, maxBatchSize, maxBatchTime, logger, telemetryLogger)
}

// NewArgoWorkflowCollector creates a collector for Argo Workflows. The runs of
// an excluded CronWorkflow are excluded with it.
func NewArgoWorkflowCollector(
	dynamicClient dynamic.Interface,
	namespaces []string,
	excludedCronWorkflows []ExcludedCronWorkflow,
	maxBatchSize int,
	maxBatchTime time.Duration,
	logger logr.Logger,
	telemetryLogger telemetry_logger.Logger,
) *ArgoWorkflowsCollector {
	return newArgoWorkflowsCollector(ArgoWorkflow, dynamicClient, namespaces, excludedCronWorkflows, maxBatchSize, maxBatchTime, logger, telemetryLogger)
}

func newArgoWorkflowsCollector(
	resourceType ResourceType,
	dynamicClient dynamic.Interface,
	namespaces []string,
	excludedCronWorkflows []ExcludedCronWorkflow,
	maxBatchSize int,
	maxBatchTime time.Duration,
	logger logr.Logger,
	telemetryLogger telemetry_logger.Logger,
) *ArgoWorkflowsCollector {
	excluded := make(map[types.NamespacedName]bool, len(excludedCronWorkflows))
	for _, w := range excludedCronWorkflows {
		excluded[types.NamespacedName{Namespace: w.Namespace, Name: w.Name}] = true
	}

	batchChan := make(chan CollectedResource, 100)
	resourceChan := make(chan []CollectedResource, 100)
	batcher := NewResourcesBatcher(maxBatchSize, maxBatchTime, batchChan, resourceChan, logger)

	return &ArgoWorkflowsCollector{
		resourceType:    resourceType,
		dynamicClient:   dynamicClient,
		batchChan:       batchChan,
		resourceChan:    resourceChan,
		batcher:         batcher,
		stopCh:          make(chan struct{}),
		informers:       make(map[string]cache.SharedIndexInformer),
		informerStopChs: make(map[string]chan struct{}),
		namespaces:      namespaces,
		excluded:        excluded,
		logger:          logger.WithName("argo-workflows-collector").WithValues("resourceType", resourceType.String()),
		telemetryLogger: telemetryLogger,
	}
}

// Start begins watching the collector's kind.
func (c *ArgoWorkflowsCollector) Start(ctx context.Context) error {
	c.logger.Info("Starting Argo Workflows collector", "namespaces", c.namespaces)

	c.mu.RLock()
	stopped := c.stopped
	c.mu.RUnlock()
	if stopped {
		return fmt.Errorf("Argo Workflows collector has been stopped and cannot be restarted")
	}

	namespace := ""
	if len(c.namespaces) == 1 && c.namespaces[0] != "" {
		namespace = c.namespaces[0]
	}
	factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(c.dynamicClient, 0, namespace, nil)
	informer := factory.ForResource(argoWorkflowsGVRs[c.resourceType]).Informer()

	if err := informer.SetTransform(c.transform); err != nil {
		return fmt.Errorf("failed to set informer transform: %w", err)
	}

	_, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			c.handleUnstructured(obj, EventTypeAdd, "ArgoWorkflowsCollector_AddFunc")
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			if c.resourceType == ArgoWorkflow && !argoWorkflowChanged(oldObj, newObj) {
				return
			}
			c.handleUnstructured(newObj, EventTypeUpdate, "ArgoWorkflowsCollector_UpdateFunc")
		},
		DeleteFunc: func(obj interface{}) {
			if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = tombstone.Obj
			}
			c.handleUnstructured(obj, EventTypeDelete, "ArgoWorkflowsCollector_DeleteFunc")
		},
	})
	if err != nil {
		c.telemetryLogger.Report(gen.LogLevel_LOG_LEVEL_ERROR, "ArgoWorkflowsCollector_Start",
			"Failed to add event handler to informer", err,
			map[string]string{"resource": c.resourceType.String()})
		return fmt.Errorf("failed to add event handler to informer for Argo Workflows: %w", err)
	}

	key := c.resourceType.String()
	stopCh := make(chan struct{})
	c.mu.Lock()
	c.informers[key] = informer
	c.informerStopChs[key] = stopCh
	c.mu.Unlock()

	go informer.Run(stopCh)

	syncCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if !cache.WaitForCacheSync(syncCtx.Done(), informer.HasSynced) {
		c.telemetryLogger.Report(gen.LogLevel_LOG_LEVEL_ERROR, "ArgoWorkflowsCollector_Start",
			"Timeout waiting for cache to sync", fmt.Errorf("cache sync timeout"),
			map[string]string{"resource": c.resourceType.String(), "timeout": "30s"})
		c.mu.Lock()
		if ch, ok := c.informerStopChs[key]; ok {
			close(ch)
			delete(c.informerStopChs, key)
			delete(c.informers, key)
		}
		c.mu.Unlock()
		return fmt.Errorf("timeout waiting for the Argo Workflows cache to sync")
	}

	c.logger.Info("Successfully started informer for Argo Workflows")
	c.batcher.start()

	collectorStopCh := c.stopCh
	go func() {
		select {
		case <-ctx.Done():
			if err := c.Stop(); err != nil {
				c.logger.Error(err, "Error stopping Argo Workflows collector")
			}
		case <-collectorStopCh:
		}
	}()

	return nil
}

func (c *ArgoWorkflowsCollector) handleUnstructured(obj interface{}, eventType EventType, source string) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		c.logger.Error(nil, "Failed to convert object to unstructured", "eventType", eventType)
		c.telemetryLogger.Report(gen.LogLevel_LOG_LEVEL_ERROR, source,
			"Failed to convert object to unstructured", fmt.Errorf("type assertion failed"),
			map[string]string{"object_type": fmt.Sprintf("%T", obj)})
		return
	}
	c.handleEvent(u, eventType)
}

func (c *ArgoWorkflowsCollector) handleEvent(obj *unstructured.Unstructured, eventType EventType) {
	name := obj.GetName()
	namespace := obj.GetNamespace()

	excludedAs := name
	if c.resourceType == ArgoWorkflow {
		excludedAs = ""
		if ref := metav1.GetControllerOf(obj); ref != nil && ref.Kind == cronWorkflowKind {
			excludedAs = ref.Name
		}
	}
	if c.isExcluded(namespace, excludedAs) {
		return
	}

	resource := CollectedResource{
		ResourceType: c.resourceType,
		Object:       obj.Object,
		Timestamp:    time.Now(),
		EventType:    eventType,
		Key:          fmt.Sprintf("%s/%s", namespace, name),
	}

	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.stopped {
		return
	}

	select {
	case c.batchChan <- resource:
	case <-c.stopCh:
	}
}

// transform trims an object before the informer caches it. A Workflow is cut
// down to its entrypoint, phase and times: its node tree and stored templates
// can run to megabytes, and every run is cached.
func (c *ArgoWorkflowsCollector) transform(obj interface{}) (interface{}, error) {
	obj, err := StripMetadataTransform(obj)
	if err != nil || c.resourceType != ArgoWorkflow {
		return obj, err
	}
	if u, ok := obj.(*unstructured.Unstructured); ok {
		keepNested(u.Object, "spec", "entrypoint")
		keepNested(u.Object, "status", "phase", "startedAt", "finishedAt")
	}
	return obj, nil
}

// keepNested drops every key of object[field] but keys.
func keepNested(object map[string]interface{}, field string, keys ...string) {
	nested, ok := object[field].(map[string]interface{})
	if !ok {
		return
	}
	for k := range nested {
		if !slices.Contains(keys, k) {
			delete(nested, k)
		}
	}
}

// argoWorkflowChanged reports whether an update changes what the backend keeps
// of a run. The controller writes a running Workflow on every step.
func argoWorkflowChanged(oldObj, newObj interface{}) bool {
	before, okBefore := oldObj.(*unstructured.Unstructured)
	after, okAfter := newObj.(*unstructured.Unstructured)
	if !okBefore || !okAfter {
		return true
	}
	phase := func(u *unstructured.Unstructured) string {
		p, _, _ := unstructured.NestedString(u.Object, "status", "phase")
		return p
	}
	owner := func(u *unstructured.Unstructured) types.UID {
		if ref := metav1.GetControllerOf(u); ref != nil {
			return ref.UID
		}
		return ""
	}
	return phase(before) != phase(after) || owner(before) != owner(after)
}

func (c *ArgoWorkflowsCollector) isExcluded(namespace, name string) bool {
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
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.excluded[types.NamespacedName{Namespace: namespace, Name: name}]
}

// Stop shuts the collector down; it is safe to call more than once.
func (c *ArgoWorkflowsCollector) Stop() error {
	c.logger.Info("Stopping Argo Workflows collector")

	c.stopOnce.Do(func() {
		// Release senders parked on a full batchChan before taking the write
		// lock: they hold the read lock, so the reverse order deadlocks.
		close(c.stopCh)

		c.mu.Lock()
		c.stopped = true
		for key, stopCh := range c.informerStopChs {
			c.logger.Info("Stopping informer", "resource", key)
			close(stopCh)
		}
		c.informers = make(map[string]cache.SharedIndexInformer)
		c.informerStopChs = make(map[string]chan struct{})
		close(c.batchChan)
		c.mu.Unlock()

		if c.batcher != nil {
			c.batcher.stop()
		}
	})

	return nil
}

// GetResourceChannel returns the channel for collected resource batches.
func (c *ArgoWorkflowsCollector) GetResourceChannel() <-chan []CollectedResource {
	return c.resourceChan
}

// GetType returns the collector's type key, which must equal the ResourceType string.
func (c *ArgoWorkflowsCollector) GetType() string {
	return c.resourceType.String()
}

// IsAvailable reports whether the kind's CRD is served and may be listed.
func (c *ArgoWorkflowsCollector) IsAvailable(ctx context.Context) bool {
	_, err := c.dynamicClient.Resource(argoWorkflowsGVRs[c.resourceType]).List(ctx, metav1.ListOptions{Limit: 1})
	if err != nil {
		c.logger.V(1).Info("Argo Workflows resources not available in the cluster", "error", err.Error())
		return false
	}
	return true
}

// AddResource manually adds an object to be processed.
func (c *ArgoWorkflowsCollector) AddResource(resource interface{}) error {
	u, ok := resource.(*unstructured.Unstructured)
	if !ok {
		return fmt.Errorf("expected *unstructured.Unstructured, got %T", resource)
	}
	c.handleEvent(u, EventTypeAdd)
	return nil
}
