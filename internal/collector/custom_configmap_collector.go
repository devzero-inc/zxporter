package collector

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	telemetry_logger "github.com/devzero-inc/zxporter/internal/logger"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
)

const (
	// customConfigMapMinSendInterval is the least time between two updates of
	// one ConfigMap; only its newest state in each interval is sent.
	customConfigMapMinSendInterval = 15 * time.Minute

	// customConfigMapResendInterval is how often an unchanged ConfigMap is sent
	// again. dakr deletes what it has not heard of for 72 hours, so this must
	// stay well below that.
	customConfigMapResendInterval = 24 * time.Hour

	customConfigMapGetTimeout = 30 * time.Second
)

// sentCustomConfigMap is what was last sent for one ConfigMap.
type sentCustomConfigMap struct {
	identity CustomConfigMapPayload
	hash     [sha256.Size]byte
	at       time.Time
}

// CustomConfigMapCollector sends the ConfigMaps a user selected with
// zxporter.customConfigMaps, sanitized (SanitizeCustomConfigMap).
//
// It watches metadata only, so the content of a ConfigMap no rule selects is
// neither requested nor cached. A change puts the ConfigMap's name on a queue,
// and one worker fetches it and decides from its current state alone: send it,
// report it gone, or nothing. That makes the order of events, and which of
// several overlapping watches reported them, irrelevant.
type CustomConfigMapCollector struct {
	client          kubernetes.Interface
	metadataClient  metadata.Interface
	rules           *CustomConfigMapRules
	batchChan       chan CollectedResource
	resourceChan    chan []CollectedResource
	batcher         *ResourcesBatcher
	queue           workqueue.TypedRateLimitingInterface[types.NamespacedName]
	stopCh          chan struct{}
	stopOnce        sync.Once
	worker          sync.WaitGroup
	logger          logr.Logger
	telemetryLogger telemetry_logger.Logger

	// mu guards started, sent and the lifetime of batchChan.
	mu      sync.Mutex
	started bool
	sent    map[types.NamespacedName]sentCustomConfigMap

	now func() time.Time
}

// NewCustomConfigMapCollector creates a collector for the given rules.
func NewCustomConfigMapCollector(
	client kubernetes.Interface,
	metadataClient metadata.Interface,
	rules *CustomConfigMapRules,
	maxBatchSize int,
	maxBatchTime time.Duration,
	logger logr.Logger,
	telemetryLogger telemetry_logger.Logger,
) *CustomConfigMapCollector {
	batchChan := make(chan CollectedResource, 100)
	resourceChan := make(chan []CollectedResource, 100)
	return &CustomConfigMapCollector{
		client:         client,
		metadataClient: metadataClient,
		rules:          rules,
		batchChan:      batchChan,
		resourceChan:   resourceChan,
		batcher:        NewResourcesBatcher(maxBatchSize, maxBatchTime, batchChan, resourceChan, logger),
		queue: workqueue.NewTypedRateLimitingQueue(
			workqueue.NewTypedItemExponentialFailureRateLimiter[types.NamespacedName](time.Second, 5*time.Minute),
		),
		stopCh:          make(chan struct{}),
		logger:          logger.WithName("custom-configmap-collector"),
		telemetryLogger: telemetryLogger,
		sent:            map[types.NamespacedName]sentCustomConfigMap{},
		now:             time.Now,
	}
}

// Start begins watching. It does not wait for the informers to sync: a
// namespace that cannot be listed must not hold back the others, or zxporter.
func (c *CustomConfigMapCollector) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case <-c.stopCh:
		return errors.New("custom ConfigMap collector has been stopped and cannot be restarted")
	default:
	}
	if c.started {
		return nil
	}

	watches := c.rules.watches()
	c.logger.Info("Starting custom ConfigMap collector", "rules", c.rules.String(), "watches", len(watches))
	informers := make([]cache.SharedIndexInformer, 0, len(watches))
	for _, watch := range watches {
		informer, err := c.newInformer(watch)
		if err != nil {
			return err
		}
		informers = append(informers, informer)
	}

	c.started = true
	c.batcher.start()
	for _, informer := range informers {
		go informer.Run(c.stopCh)
	}
	c.worker.Add(1)
	go c.runWorker()
	go func() {
		select {
		case <-ctx.Done():
			c.Stop() //nolint:errcheck
		case <-c.stopCh:
		}
	}()
	return nil
}

func (c *CustomConfigMapCollector) newInformer(watch customConfigMapWatch) (cache.SharedIndexInformer, error) {
	informer := metadatainformer.NewFilteredMetadataInformer(
		c.metadataClient, corev1.SchemeGroupVersion.WithResource("configmaps"), watch.namespace, 0, cache.Indexers{},
		func(options *metav1.ListOptions) {
			options.LabelSelector = watch.labelSelector
			options.FieldSelector = watch.fieldSelector
		},
	).Informer()
	if err := informer.SetTransform(StripMetadataTransform); err != nil {
		return nil, fmt.Errorf("setting informer transform: %w", err)
	}
	// The reflector retries with a backoff on its own.
	if err := informer.SetWatchErrorHandler(func(_ *cache.Reflector, err error) {
		c.logger.Error(err, "Cannot watch ConfigMaps, retrying", "namespace", watch.namespace,
			"labelSelector", watch.labelSelector, "fieldSelector", watch.fieldSelector,
			"forbidden", apierrors.IsForbidden(err))
	}); err != nil {
		return nil, fmt.Errorf("setting watch error handler: %w", err)
	}
	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.enqueue,
		UpdateFunc: func(_, obj interface{}) { c.enqueue(obj) },
		DeleteFunc: c.enqueue,
	}); err != nil {
		return nil, fmt.Errorf("adding event handler: %w", err)
	}
	return informer, nil
}

// enqueue queues a ConfigMap that a rule selects, or that was sent before and
// may have to be reported gone.
func (c *CustomConfigMapCollector) enqueue(obj interface{}) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	object, err := meta.Accessor(obj)
	if err != nil {
		return
	}
	key := types.NamespacedName{Namespace: object.GetNamespace(), Name: object.GetName()}
	c.mu.Lock()
	_, wasSent := c.sent[key]
	c.mu.Unlock()
	if wasSent || c.rules.Selects(object) {
		c.queue.Add(key)
	}
}

func (c *CustomConfigMapCollector) runWorker() {
	defer c.worker.Done()
	for {
		key, shutdown := c.queue.Get()
		if shutdown {
			return
		}
		again, err := c.process(key)
		switch {
		case err != nil:
			c.logger.Error(err, "Failed to collect ConfigMap, retrying", "configMap", key.String())
			c.queue.AddRateLimited(key)
		default:
			c.queue.Forget(key)
			if again > 0 {
				c.queue.AddAfter(key, again)
			}
		}
		c.queue.Done(key)
	}
}

// process brings dakr up to date with one ConfigMap, and returns when to look
// at it again: when a held-back update may go out, or when the daily resend is
// due. Zero means not until it changes.
func (c *CustomConfigMapCollector) process(key types.NamespacedName) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), customConfigMapGetTimeout)
	defer cancel()
	cm, err := c.client.CoreV1().ConfigMaps(key.Namespace).Get(ctx, key.Name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return 0, fmt.Errorf("getting ConfigMap: %w", err)
	}

	c.mu.Lock()
	previous, wasSent := c.sent[key]
	c.mu.Unlock()

	var keys []string
	selected := false
	if err == nil {
		keys, selected = c.rules.AllowedKeys(cm)
	}
	if !selected {
		if wasSent {
			return 0, c.sendGone(key, previous)
		}
		return 0, nil
	}
	if wasSent && previous.identity.UID != string(cm.UID) {
		// Deleted and created again under the same name.
		if err := c.sendGone(key, previous); err != nil {
			return 0, err
		}
		wasSent = false
	}

	payload, err := SanitizeCustomConfigMap(cm, keys)
	if err != nil {
		return 0, err
	}
	raw, err := marshalCustomConfigMap(payload)
	if err != nil {
		return 0, err
	}
	hash := sha256.Sum256(raw)
	now := c.now()
	eventType := EventTypeAdd
	if wasSent {
		eventType = EventTypeUpdate
		wait := customConfigMapMinSendInterval
		if hash == previous.hash {
			wait = customConfigMapResendInterval
		}
		if age := now.Sub(previous.at); age < wait {
			return wait - age, nil
		}
	}

	if withheld := withheldKeys(payload); len(withheld) > 0 {
		c.logger.Info("ConfigMap keys withheld", "configMap", key.String(), "keys", withheld)
	}
	if !c.send(key, raw, eventType) {
		return 0, nil
	}
	c.mu.Lock()
	c.sent[key] = sentCustomConfigMap{identity: customConfigMapIdentity(cm), hash: hash, at: now}
	c.mu.Unlock()
	return customConfigMapResendInterval, nil
}

func (c *CustomConfigMapCollector) sendGone(key types.NamespacedName, previous sentCustomConfigMap) error {
	raw, err := marshalCustomConfigMap(previous.identity)
	if err != nil {
		return err
	}
	if c.send(key, raw, EventTypeDelete) {
		c.mu.Lock()
		delete(c.sent, key)
		c.mu.Unlock()
	}
	return nil
}

// send hands one payload to the batcher. It reports false when the collector
// is stopping. Only the worker calls it, and Stop closes batchChan after the
// worker has returned.
func (c *CustomConfigMapCollector) send(key types.NamespacedName, raw json.RawMessage, eventType EventType) bool {
	select {
	case <-c.stopCh:
		return false
	case c.batchChan <- CollectedResource{
		ResourceType: CustomConfigMap,
		Object:       raw,
		Timestamp:    c.now(),
		EventType:    eventType,
		Key:          key.String(),
	}:
		return true
	}
}

// Stop shuts down the collector. It is safe to call more than once.
func (c *CustomConfigMapCollector) Stop() error {
	c.stopOnce.Do(func() {
		c.logger.Info("Stopping custom ConfigMap collector")
		c.mu.Lock()
		close(c.stopCh)
		c.mu.Unlock()
		c.queue.ShutDown()
		c.worker.Wait()
		close(c.batchChan)
		c.batcher.stop()
	})
	return nil
}

// GetResourceChannel returns the output channel for batched resources.
func (c *CustomConfigMapCollector) GetResourceChannel() <-chan []CollectedResource {
	return c.resourceChan
}

// GetType returns the string key used to identify this collector.
func (c *CustomConfigMapCollector) GetType() string {
	return CustomConfigMap.String()
}

// IsAvailable reports whether there is anything to collect. The reconciler
// registers the collector only when there are rules, so this is a second lock.
func (c *CustomConfigMapCollector) IsAvailable(_ context.Context) bool {
	return !c.rules.Empty()
}

// AddResource queues a ConfigMap by hand.
func (c *CustomConfigMapCollector) AddResource(resource interface{}) error {
	cm, ok := resource.(*corev1.ConfigMap)
	if !ok {
		return fmt.Errorf("expected *corev1.ConfigMap, got %T", resource)
	}
	c.enqueue(cm)
	return nil
}
