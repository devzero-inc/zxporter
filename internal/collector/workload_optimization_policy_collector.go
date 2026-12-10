package collector

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"time"

	telemetry_logger "github.com/devzero-inc/zxporter/internal/logger"
	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
)

// workloadOptimizationPolicyManifestPeriod is how often the presence manifest
// is sent. The control plane treats a CR missing from a newer manifest as
// deleted, so the manifest is the only authority on what is in the cluster.
const workloadOptimizationPolicyManifestPeriod = 10 * time.Minute

// WorkloadOptimizationPolicyCollector watches the cluster-scoped
// WorkloadOptimizationPolicy CRs, reports each one to the control plane, and
// periodically sends an authoritative presence manifest listing all of them.
//
// Unlike WorkloadRuleCollector it ignores status changes: only the spec is
// authored in Git, and the control plane never reads status back.
type WorkloadOptimizationPolicyCollector struct {
	client          dynamic.Interface
	informerFactory dynamicinformer.DynamicSharedInformerFactory
	informer        cache.SharedIndexInformer
	batchChan       chan CollectedResource
	resourceChan    chan []CollectedResource
	batcher         *ResourcesBatcher
	stopCh          chan struct{}
	stopOnce        sync.Once
	mu              sync.RWMutex
	stopped         bool
	// manifestPeriod is a field so tests can shorten it.
	manifestPeriod  time.Duration
	logger          logr.Logger
	telemetryLogger telemetry_logger.Logger
}

// WorkloadOptimizationPolicy CRD resource identifier. The CR is cluster-scoped.
var workloadOptimizationPolicyGVR = schema.GroupVersionResource{
	Group:    "dakr.devzero.io",
	Version:  "v1alpha1",
	Resource: "workloadoptimizationpolicies",
}

// NewWorkloadOptimizationPolicyCollector creates a collector for
// WorkloadOptimizationPolicy CRs.
func NewWorkloadOptimizationPolicyCollector(
	client dynamic.Interface,
	maxBatchSize int,
	maxBatchTime time.Duration,
	logger logr.Logger,
	telemetryLogger telemetry_logger.Logger,
) *WorkloadOptimizationPolicyCollector {
	batchChan := make(chan CollectedResource, 100)
	resourceChan := make(chan []CollectedResource, 100)

	batcher := NewResourcesBatcher(maxBatchSize, maxBatchTime, batchChan, resourceChan, logger)

	return &WorkloadOptimizationPolicyCollector{
		client:          client,
		batchChan:       batchChan,
		resourceChan:    resourceChan,
		batcher:         batcher,
		stopCh:          make(chan struct{}),
		manifestPeriod:  workloadOptimizationPolicyManifestPeriod,
		logger:          logger.WithName("workload-optimization-policy-collector"),
		telemetryLogger: telemetryLogger,
	}
}

// Start begins the WorkloadOptimizationPolicy collection process.
func (c *WorkloadOptimizationPolicyCollector) Start(ctx context.Context) error {
	c.logger.Info("Starting WorkloadOptimizationPolicy collector")

	c.informerFactory = dynamicinformer.NewDynamicSharedInformerFactory(c.client, 60*time.Second)
	c.informer = c.informerFactory.ForResource(workloadOptimizationPolicyGVR).Informer()

	if err := c.informer.SetTransform(StripMetadataTransform); err != nil {
		return fmt.Errorf("failed to set WorkloadOptimizationPolicy informer transform: %w", err)
	}

	_, err := c.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			policy, ok := obj.(*unstructured.Unstructured)
			if !ok {
				c.logger.Error(nil, "WorkloadOptimizationPolicy AddFunc: failed to convert object to unstructured")
				return
			}
			c.handlePolicyEvent(policy, EventTypeAdd)
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			oldPolicy, okOld := oldObj.(*unstructured.Unstructured)
			newPolicy, okNew := newObj.(*unstructured.Unstructured)
			if !okOld || !okNew {
				return
			}
			// Resyncs and status writes carry the same spec; only a spec edit is news.
			if specChanged(oldPolicy, newPolicy) {
				c.handlePolicyEvent(newPolicy, EventTypeUpdate)
			}
		},
		DeleteFunc: func(obj interface{}) {
			policy, ok := obj.(*unstructured.Unstructured)
			if !ok {
				// Handle tombstone (object already deleted from cache)
				if tombstone, isTombstone := obj.(cache.DeletedFinalStateUnknown); isTombstone {
					if policy, ok = tombstone.Obj.(*unstructured.Unstructured); ok {
						c.handlePolicyEvent(policy, EventTypeDelete)
						return
					}
				}
				c.logger.Error(nil, "WorkloadOptimizationPolicy DeleteFunc: failed to convert object")
				return
			}
			c.handlePolicyEvent(policy, EventTypeDelete)
		},
	})
	if err != nil {
		return fmt.Errorf("failed to add event handler: %w", err)
	}

	c.informerFactory.Start(c.stopCh)

	c.logger.Info("Waiting for WorkloadOptimizationPolicy informer cache to sync")
	if !cache.WaitForCacheSync(ctx.Done(), c.informer.HasSynced) {
		// The informer factory runs on stopCh, not ctx, and the manager does
		// not stop a collector whose Start failed: stop it here, or its
		// reflector keeps listing and watching.
		_ = c.Stop()
		return fmt.Errorf("failed to sync WorkloadOptimizationPolicy cache")
	}

	c.batcher.start()

	stopCh := c.stopCh
	go func() {
		select {
		case <-ctx.Done():
			_ = c.Stop()
		case <-stopCh:
		}
	}()
	go c.runManifestLoop(stopCh)

	return nil
}

// runManifestLoop sends a manifest right after the cache has synced, then one
// per period, until the collector stops. Each periodic manifest is preceded by
// a re-send of every cached CR; the first is not, because the informer's
// initial list has just delivered an ADD for each of them.
func (c *WorkloadOptimizationPolicyCollector) runManifestLoop(stopCh <-chan struct{}) {
	c.sendManifest(false)

	ticker := time.NewTicker(c.manifestPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			c.sendManifest(true)
		}
	}
}

// sendManifest lists every policy in the informer cache and sends the list as
// one manifest item. It sends when the list is empty too: the control plane
// reads an empty manifest as "no policy CRs here", and silence as nothing.
//
// With resend, it first sends every listed CR again as an UPDATE event. Events
// are sent once, so an ADD or UPDATE lost on the way (a control plane that
// failed to record it, or did not yet know the resource type) would otherwise
// leave the policy missing or stale until the CR is next edited, and a CR
// recreated under the same name could be finalised as deleted. The control
// plane ignores a report at a uid and generation it already holds, so a
// re-send costs one locked read. The re-sends go before the manifest, from the
// same cache read, so the manifest is applied to rows that already reflect
// the CRs it lists.
func (c *WorkloadOptimizationPolicyCollector) sendManifest(resend bool) {
	// observedAt is the moment the cache is read, not the moment of sending.
	observedAt := time.Now().UTC()

	cached := c.informer.GetStore().List()
	items := make([]interface{}, 0, len(cached))
	policies := make([]*unstructured.Unstructured, 0, len(cached))
	for _, obj := range cached {
		policy, ok := obj.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		policies = append(policies, policy)
		items = append(items, map[string]interface{}{
			"name":       policy.GetName(),
			"uid":        string(policy.GetUID()),
			"generation": policy.GetGeneration(),
		})
	}

	if resend {
		for _, policy := range policies {
			c.handlePolicyEvent(policy, EventTypeUpdate)
		}
	}

	c.send(CollectedResource{
		ResourceType: WorkloadOptimizationPolicyManifest,
		Object: map[string]interface{}{
			"observedAt": observedAt.Format(time.RFC3339Nano),
			"items":      items,
		},
		Timestamp: observedAt,
		EventType: EventTypeUpdate,
		Key:       "workload_optimization_policy_manifest",
	})
}

func (c *WorkloadOptimizationPolicyCollector) handlePolicyEvent(
	policy *unstructured.Unstructured,
	eventType EventType,
) {
	c.logger.Info("Sending WorkloadOptimizationPolicy event to control plane",
		"name", policy.GetName(), "eventType", eventType.String())
	c.send(CollectedResource{
		ResourceType: WorkloadOptimizationPolicy,
		Object:       policy,
		Timestamp:    time.Now().UTC(),
		EventType:    eventType,
		Key:          policy.GetName(),
	})
}

// send queues resource for the batcher, or drops it once the collector is
// stopping. A send blocked on a full batchChan holds mu's read lock, so it
// gives up on stopCh: Stop closes stopCh before it takes the write lock.
func (c *WorkloadOptimizationPolicyCollector) send(resource CollectedResource) {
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

// specChanged reports whether the spec differs between two versions of a CR.
func specChanged(oldObj, newObj *unstructured.Unstructured) bool {
	oldSpec, _, _ := unstructured.NestedMap(oldObj.Object, "spec")
	newSpec, _, _ := unstructured.NestedMap(newObj.Object, "spec")
	return !reflect.DeepEqual(oldSpec, newSpec)
}

// Stop gracefully shuts down the collector.
func (c *WorkloadOptimizationPolicyCollector) Stop() error {
	c.logger.Info("Stopping WorkloadOptimizationPolicy collector")

	c.stopOnce.Do(func() {
		close(c.stopCh)

		// Lock to ensure no in-flight sender is writing to batchChan.
		c.mu.Lock()
		c.stopped = true
		close(c.batchChan)
		c.batchChan = nil
		c.mu.Unlock()
	})

	if c.batcher != nil {
		c.batcher.stop()
	}
	return nil
}

// GetResourceChannel returns the channel for collected resource batches.
func (c *WorkloadOptimizationPolicyCollector) GetResourceChannel() <-chan []CollectedResource {
	return c.resourceChan
}

// GetType returns the type of resource this collector handles.
func (c *WorkloadOptimizationPolicyCollector) GetType() string {
	return "workload_optimization_policy"
}

// IsAvailable stays false until the WorkloadOptimizationPolicy CRD exists.
func (c *WorkloadOptimizationPolicyCollector) IsAvailable(ctx context.Context) bool {
	_, err := c.client.Resource(workloadOptimizationPolicyGVR).List(ctx, metav1.ListOptions{Limit: 1})
	if err == nil {
		return true
	}
	if isResourceTypeUnavailableError(err) {
		c.logger.V(1).Info("WorkloadOptimizationPolicy CRD not installed in cluster", "error", err.Error())
		return false
	}
	c.logger.Error(err, "Error checking WorkloadOptimizationPolicy resource availability")
	return false
}

// AddResource manually adds a WorkloadOptimizationPolicy to be processed.
func (c *WorkloadOptimizationPolicyCollector) AddResource(resource interface{}) error {
	policy, ok := resource.(*unstructured.Unstructured)
	if !ok {
		return fmt.Errorf("expected *unstructured.Unstructured, got %T", resource)
	}
	c.handlePolicyEvent(policy, EventTypeAdd)
	return nil
}
