package collector

import (
	"context"
	"fmt"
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

const workerDeploymentKind = "WorkerDeployment"

// workerDeploymentGVR is Cursor's worker pool. Temporal ships an unrelated
// WorkerDeployment kind in temporal.io; only this group is collected.
var workerDeploymentGVR = schema.GroupVersionResource{
	Group:    "workers.cursor.com",
	Version:  "v1",
	Resource: "workerdeployments",
}

// WorkerDeploymentCollector watches Cursor WorkerDeployment resources.
type WorkerDeploymentCollector struct {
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

// NewWorkerDeploymentCollector creates a collector for Cursor WorkerDeployments.
func NewWorkerDeploymentCollector(
	dynamicClient dynamic.Interface,
	namespaces []string,
	excludedWorkerDeployments []ExcludedWorkerDeployment,
	maxBatchSize int,
	maxBatchTime time.Duration,
	logger logr.Logger,
	telemetryLogger telemetry_logger.Logger,
) *WorkerDeploymentCollector {
	excluded := make(map[types.NamespacedName]bool, len(excludedWorkerDeployments))
	for _, w := range excludedWorkerDeployments {
		excluded[types.NamespacedName{Namespace: w.Namespace, Name: w.Name}] = true
	}

	batchChan := make(chan CollectedResource, 100)
	resourceChan := make(chan []CollectedResource, 100)
	batcher := NewResourcesBatcher(maxBatchSize, maxBatchTime, batchChan, resourceChan, logger)

	return &WorkerDeploymentCollector{
		dynamicClient:   dynamicClient,
		batchChan:       batchChan,
		resourceChan:    resourceChan,
		batcher:         batcher,
		stopCh:          make(chan struct{}),
		informers:       make(map[string]cache.SharedIndexInformer),
		informerStopChs: make(map[string]chan struct{}),
		namespaces:      namespaces,
		excluded:        excluded,
		logger:          logger.WithName("worker-deployment-collector"),
		telemetryLogger: telemetryLogger,
	}
}

// Start begins watching WorkerDeployment resources.
func (c *WorkerDeploymentCollector) Start(ctx context.Context) error {
	c.logger.Info("Starting WorkerDeployment collector", "namespaces", c.namespaces)

	c.mu.RLock()
	stopped := c.stopped
	c.mu.RUnlock()
	if stopped {
		return fmt.Errorf("WorkerDeployment collector has been stopped and cannot be restarted")
	}

	namespace := ""
	if len(c.namespaces) == 1 && c.namespaces[0] != "" {
		namespace = c.namespaces[0]
	}
	factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(c.dynamicClient, 0, namespace, nil)
	informer := factory.ForResource(workerDeploymentGVR).Informer()

	if err := informer.SetTransform(StripMetadataTransform); err != nil {
		return fmt.Errorf("failed to set informer transform: %w", err)
	}

	_, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			c.handleUnstructured(obj, EventTypeAdd, "WorkerDeploymentCollector_AddFunc")
		},
		UpdateFunc: func(_, newObj interface{}) {
			c.handleUnstructured(newObj, EventTypeUpdate, "WorkerDeploymentCollector_UpdateFunc")
		},
		DeleteFunc: func(obj interface{}) {
			if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = tombstone.Obj
			}
			c.handleUnstructured(obj, EventTypeDelete, "WorkerDeploymentCollector_DeleteFunc")
		},
	})
	if err != nil {
		c.telemetryLogger.Report(gen.LogLevel_LOG_LEVEL_ERROR, "WorkerDeploymentCollector_Start",
			"Failed to add event handler to informer", err,
			map[string]string{"resource": workerDeploymentGVR.Resource})
		return fmt.Errorf("failed to add event handler to informer for WorkerDeployments: %w", err)
	}

	key := "worker-deployments"
	stopCh := make(chan struct{})
	c.mu.Lock()
	c.informers[key] = informer
	c.informerStopChs[key] = stopCh
	c.mu.Unlock()

	go informer.Run(stopCh)

	syncCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if !cache.WaitForCacheSync(syncCtx.Done(), informer.HasSynced) {
		c.telemetryLogger.Report(gen.LogLevel_LOG_LEVEL_ERROR, "WorkerDeploymentCollector_Start",
			"Timeout waiting for cache to sync", fmt.Errorf("cache sync timeout"),
			map[string]string{"resource": workerDeploymentGVR.Resource, "timeout": "30s"})
		c.mu.Lock()
		if ch, ok := c.informerStopChs[key]; ok {
			close(ch)
			delete(c.informerStopChs, key)
			delete(c.informers, key)
		}
		c.mu.Unlock()
		return fmt.Errorf("timeout waiting for WorkerDeployments cache to sync")
	}

	c.logger.Info("Successfully started informer for WorkerDeployments")
	c.batcher.start()

	collectorStopCh := c.stopCh
	go func() {
		select {
		case <-ctx.Done():
			if err := c.Stop(); err != nil {
				c.logger.Error(err, "Error stopping WorkerDeployment collector")
			}
		case <-collectorStopCh:
		}
	}()

	return nil
}

func (c *WorkerDeploymentCollector) handleUnstructured(obj interface{}, eventType EventType, source string) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		c.logger.Error(nil, "Failed to convert object to unstructured", "eventType", eventType)
		c.telemetryLogger.Report(gen.LogLevel_LOG_LEVEL_ERROR, source,
			"Failed to convert object to unstructured", fmt.Errorf("type assertion failed"),
			map[string]string{"object_type": fmt.Sprintf("%T", obj)})
		return
	}
	c.handleWorkerDeploymentEvent(u, eventType)
}

func (c *WorkerDeploymentCollector) handleWorkerDeploymentEvent(obj *unstructured.Unstructured, eventType EventType) {
	name := obj.GetName()
	namespace := obj.GetNamespace()

	if c.isExcluded(namespace, name) {
		return
	}

	resource := CollectedResource{
		ResourceType: WorkerDeployment,
		Object:       sanitizeWorkerDeployment(obj).Object,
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

// sanitizeWorkerDeployment returns a copy without spec.auth, which references
// the pool's API-key secret. The informer's cached object is left untouched.
func sanitizeWorkerDeployment(obj *unstructured.Unstructured) *unstructured.Unstructured {
	out := obj.DeepCopy()
	unstructured.RemoveNestedField(out.Object, "spec", "auth")
	return out
}

func (c *WorkerDeploymentCollector) isExcluded(namespace, name string) bool {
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
func (c *WorkerDeploymentCollector) Stop() error {
	c.logger.Info("Stopping WorkerDeployment collector")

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
func (c *WorkerDeploymentCollector) GetResourceChannel() <-chan []CollectedResource {
	return c.resourceChan
}

// GetType returns the collector's type key, which must equal the ResourceType string.
func (c *WorkerDeploymentCollector) GetType() string {
	return WorkerDeployment.String()
}

// IsAvailable reports whether the workers.cursor.com WorkerDeployment CRD is served.
func (c *WorkerDeploymentCollector) IsAvailable(ctx context.Context) bool {
	_, err := c.dynamicClient.Resource(workerDeploymentGVR).List(ctx, metav1.ListOptions{Limit: 1})
	if err != nil {
		c.logger.V(1).Info("WorkerDeployment resources not available in the cluster", "error", err.Error())
		return false
	}
	return true
}

// AddResource manually adds a WorkerDeployment to be processed.
func (c *WorkerDeploymentCollector) AddResource(resource interface{}) error {
	u, ok := resource.(*unstructured.Unstructured)
	if !ok {
		return fmt.Errorf("expected *unstructured.Unstructured, got %T", resource)
	}
	c.handleWorkerDeploymentEvent(u, EventTypeAdd)
	return nil
}
