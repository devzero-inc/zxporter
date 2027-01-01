// internal/collector/external_resource_collector.go
package collector

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	telemetry_logger "github.com/devzero-inc/zxporter/internal/logger"
	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
)

const (
	// externalResourceDiscoveryInterval is how often API discovery is re-run to
	// pick up kinds, versions and groups installed or removed after startup.
	externalResourceDiscoveryInterval = 5 * time.Minute

	// externalResourceMinSendInterval is the least time between two updates of
	// the same object. Some kinds rewrite their status continuously; only the
	// newest state in each interval is sent.
	externalResourceMinSendInterval = 15 * time.Minute

	// externalResourceResendInterval is how often an unchanged object is sent
	// again. A sent batch can still be dropped on its way to dakr, so without
	// this a lost update would never be repaired. It also keeps last_seen
	// moving: a row much older than this belongs to an object deleted while
	// zxporter was down.
	externalResourceResendInterval = 24 * time.Hour

	// externalResourceFlushInterval is how often held-back updates and due
	// re-sends are checked.
	externalResourceFlushInterval = time.Minute

	// maxExternalResourceBytes caps one object's JSON. A larger object is sent
	// as its identity and metadata only, marked truncated.
	maxExternalResourceBytes = 512 * 1024
)

// externalResourceGroups are the API groups whose objects are collected as they
// are, every kind and version included unless externalResourceOnly limits the
// group. Each one needs a matching rule in the ClusterRole (the kubebuilder
// marker in the controller, and the Helm chart).
var externalResourceGroups = []string{
	"admissionregistration.k8s.io",
	"analysis.scaleops.sh",
	"autoscaling.cast.ai",
	"castware.cast.ai",
	"live.cast.ai",
	"perfectscale.io",
	"pod-mutations.cast.ai",
	"runtime.podmotion.komodor.com",
	"sedai.dev",
	"sedai.iac",
	"thoras.ai",
}

// externalResourceOnly limits a group of externalResourceGroups to the listed
// resources. Admission webhooks and policies show what rewrites or refuses
// objects on their way into the cluster; a policy acts only through a binding.
var externalResourceOnly = map[string][]string{
	"admissionregistration.k8s.io": {
		"mutatingwebhookconfigurations", "validatingwebhookconfigurations",
		"mutatingadmissionpolicies", "mutatingadmissionpolicybindings",
		"validatingadmissionpolicies", "validatingadmissionpolicybindings",
	},
}

// externalKind is one served kind of an external resource group.
type externalKind struct {
	gvr        schema.GroupVersionResource
	kind       string
	namespaced bool
}

// externalWatch is a running informer for one kind.
type externalWatch struct {
	gvr      schema.GroupVersionResource
	kind     string
	informer cache.SharedIndexInformer
	stopCh   chan struct{}
	removed  bool // the kind is no longer served; guarded by objectsMu
}

// externalObjectState is the newest version of one object (shared with the
// informer cache, never modified) and what was last sent for it.
type externalObjectState struct {
	current  *unstructured.Unstructured
	changed  bool // current may differ from what was last sent
	sentHash [sha256.Size]byte
	lastSent time.Time
}

// ExternalResourceCollector collects every object in externalResourceGroups
// without knowing its schema. Those schemas change between releases while
// keeping the same version name, so nothing here reads a field outside
// apiVersion, kind and metadata.
type ExternalResourceCollector struct {
	dynamicClient   dynamic.Interface
	discoveryClient discovery.DiscoveryInterface
	groups          []string
	// only limits a group to the listed resources, as externalResourceOnly.
	only map[string][]string
	// namespaces limits namespaced objects when it is not empty, and
	// excludedNamespaces always does. Cluster-scoped objects are unaffected.
	namespaces         []string
	excludedNamespaces []string
	batchChan          chan CollectedResource
	resourceChan       chan []CollectedResource
	batcher            *ResourcesBatcher
	stopCh             chan struct{}
	stopOnce           sync.Once
	logger             logr.Logger
	telemetryLogger    telemetry_logger.Logger

	// chanMu guards stopped and the lifetime of batchChan: senders hold the read
	// lock, Stop takes the write lock before closing the channel.
	chanMu  sync.RWMutex
	stopped bool

	// watches is keyed by group and resource, without the version, so a version
	// change replaces the informer instead of adding a second one.
	watchesMu sync.Mutex
	watches   map[schema.GroupResource]*externalWatch

	// objectsMu is held across a send, so that a held-back update can never be
	// sent after the delete of the same object.
	objectsMu sync.Mutex
	objects   map[string]*externalObjectState

	now func() time.Time
}

// NewExternalResourceCollector creates a collector for externalResourceGroups.
func NewExternalResourceCollector(
	dynamicClient dynamic.Interface,
	discoveryClient discovery.DiscoveryInterface,
	namespaces []string,
	excludedNamespaces []string,
	maxBatchSize int,
	maxBatchTime time.Duration,
	logger logr.Logger,
	telemetryLogger telemetry_logger.Logger,
) *ExternalResourceCollector {
	batchChan := make(chan CollectedResource, 100)
	resourceChan := make(chan []CollectedResource, 100)

	return &ExternalResourceCollector{
		dynamicClient:      dynamicClient,
		discoveryClient:    discoveryClient,
		groups:             externalResourceGroups,
		only:               externalResourceOnly,
		namespaces:         namespaces,
		excludedNamespaces: excludedNamespaces,
		batchChan:          batchChan,
		resourceChan:       resourceChan,
		batcher:            NewResourcesBatcher(maxBatchSize, maxBatchTime, batchChan, resourceChan, logger),
		stopCh:             make(chan struct{}),
		logger:             logger.WithName("external-resource-collector"),
		telemetryLogger:    telemetryLogger,
		watches:            make(map[schema.GroupResource]*externalWatch),
		objects:            make(map[string]*externalObjectState),
		now:                time.Now,
	}
}

// Start begins watching. It does not wait for the informers to sync: one kind
// that cannot be listed must not hold back the others.
func (c *ExternalResourceCollector) Start(ctx context.Context) error {
	c.chanMu.RLock()
	stopped := c.stopped
	c.chanMu.RUnlock()
	if stopped {
		return fmt.Errorf("external resource collector has been stopped and cannot be restarted")
	}

	c.logger.Info("Starting external resource collector")
	c.batcher.start()
	c.refreshWatches()

	go func() {
		discoveryTicker := time.NewTicker(externalResourceDiscoveryInterval)
		defer discoveryTicker.Stop()
		flushTicker := time.NewTicker(externalResourceFlushInterval)
		defer flushTicker.Stop()
		for {
			select {
			case <-discoveryTicker.C:
				c.refreshWatches()
			case <-flushTicker.C:
				c.flushPending()
			case <-ctx.Done():
				c.Stop() //nolint:errcheck
				return
			case <-c.stopCh:
				return
			}
		}
	}()

	return nil
}

// discover lists the watchable kinds currently served in the collector's
// groups, each at the most preferred version that serves it. incomplete holds
// the groups for which some version could not be read: a kind missing from one
// of those is not known to be gone.
func (c *ExternalResourceCollector) discover() (
	kinds map[schema.GroupResource]externalKind,
	incomplete map[string]bool,
	err error,
) {
	groupList, err := c.discoveryClient.ServerGroups()
	if err != nil {
		return nil, nil, fmt.Errorf("listing API groups: %w", err)
	}

	kinds = map[schema.GroupResource]externalKind{}
	incomplete = map[string]bool{}
	for _, group := range groupList.Groups {
		if !slices.Contains(c.groups, group.Name) {
			continue
		}
		var versions []string
		if group.PreferredVersion.Version != "" {
			versions = append(versions, group.PreferredVersion.Version)
		}
		for _, v := range group.Versions {
			if v.Version != group.PreferredVersion.Version {
				versions = append(versions, v.Version)
			}
		}
		for _, version := range versions {
			gv := schema.GroupVersion{Group: group.Name, Version: version}
			list, err := c.discoveryClient.ServerResourcesForGroupVersion(gv.String())
			if err != nil || list == nil {
				incomplete[group.Name] = true
				c.logger.V(4).Info("Could not list resources", "groupVersion", gv.String(), "error", err)
				continue
			}
			for _, r := range list.APIResources {
				if strings.Contains(r.Name, "/") || // a subresource
					!slices.Contains(r.Verbs, "list") || !slices.Contains(r.Verbs, "watch") {
					continue
				}
				if only, limited := c.only[group.Name]; limited && !slices.Contains(only, r.Name) {
					continue
				}
				key := schema.GroupResource{Group: group.Name, Resource: r.Name}
				if _, found := kinds[key]; !found {
					kinds[key] = externalKind{gvr: gv.WithResource(r.Name), kind: r.Kind, namespaced: r.Namespaced}
				}
			}
		}
	}
	return kinds, incomplete, nil
}

// refreshWatches starts an informer for every newly served kind, replaces one
// whose version changed, and stops one whose kind is no longer served.
func (c *ExternalResourceCollector) refreshWatches() {
	kinds, incomplete, err := c.discover()
	if err != nil {
		c.logger.Error(err, "External resource discovery failed, keeping current watches")
		return
	}

	c.watchesMu.Lock()
	defer c.watchesMu.Unlock()
	select {
	case <-c.stopCh:
		return
	default:
	}

	for key, watch := range c.watches {
		kind, served := kinds[key]
		if (served && kind.gvr == watch.gvr) || incomplete[key.Group] {
			continue
		}
		close(watch.stopCh)
		delete(c.watches, key)
		if !served {
			c.deleteRemovedKind(watch)
			c.logger.Info("Stopped watching removed kind", "resource", key.String())
		}
	}

	for key, kind := range kinds {
		if _, watched := c.watches[key]; watched {
			continue
		}
		watch, err := c.startWatch(kind)
		if err != nil {
			// Not recorded, so the next refresh retries it.
			c.logger.Error(err, "Failed to watch external resource", "resource", kind.gvr.String())
			continue
		}
		c.watches[key] = watch
		c.logger.Info("Watching external resource", "resource", kind.gvr.String())
	}
}

// deleteRemovedKind reports the delete of every object of a kind that is no
// longer served. Closing an informer's stopCh does not wait for its handlers:
// an event may still arrive, or be lost. So changes that arrive from here on are
// ignored, and objects that already left the informer's cache are deleted too.
func (c *ExternalResourceCollector) deleteRemovedKind(watch *externalWatch) {
	c.objectsMu.Lock()
	watch.removed = true
	c.objectsMu.Unlock()

	for _, obj := range watch.informer.GetStore().List() {
		c.handleDelete(obj)
	}

	var left []*unstructured.Unstructured
	c.objectsMu.Lock()
	for _, state := range c.objects {
		if state.current.GroupVersionKind().GroupKind() == (schema.GroupKind{Group: watch.gvr.Group, Kind: watch.kind}) {
			left = append(left, state.current)
		}
	}
	c.objectsMu.Unlock()
	for _, obj := range left {
		c.handleDelete(obj)
	}
}

func (c *ExternalResourceCollector) startWatch(kind externalKind) (*externalWatch, error) {
	namespace := metav1.NamespaceAll
	if kind.namespaced && len(c.namespaces) == 1 {
		namespace = c.namespaces[0]
	}
	informer := dynamicinformer.NewFilteredDynamicInformer(
		c.dynamicClient, kind.gvr, namespace, 0, cache.Indexers{}, nil,
	).Informer()
	if err := informer.SetTransform(StripMetadataTransform); err != nil {
		return nil, fmt.Errorf("setting informer transform: %w", err)
	}
	watch := &externalWatch{gvr: kind.gvr, kind: kind.kind, informer: informer, stopCh: make(chan struct{})}
	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if u, ok := obj.(*unstructured.Unstructured); ok {
				c.handleWatchChange(watch, u, EventTypeAdd)
			}
		},
		UpdateFunc: func(_, newObj interface{}) {
			if u, ok := newObj.(*unstructured.Unstructured); ok {
				c.handleWatchChange(watch, u, EventTypeUpdate)
			}
		},
		DeleteFunc: c.handleDelete,
	}); err != nil {
		return nil, fmt.Errorf("adding event handler: %w", err)
	}

	go informer.Run(watch.stopCh)
	return watch, nil
}

// handleWatchChange handles a change reported by watch, unless its kind was
// removed: the object's delete was already sent then.
func (c *ExternalResourceCollector) handleWatchChange(
	watch *externalWatch,
	obj *unstructured.Unstructured,
	eventType EventType,
) {
	c.objectsMu.Lock()
	defer c.objectsMu.Unlock()
	if !watch.removed {
		c.changeLocked(obj, eventType)
	}
}

// handleChange sends a new or changed object, or holds it back when the same
// object was sent less than externalResourceMinSendInterval ago.
func (c *ExternalResourceCollector) handleChange(obj *unstructured.Unstructured, eventType EventType) {
	c.objectsMu.Lock()
	defer c.objectsMu.Unlock()
	c.changeLocked(obj, eventType)
}

// changeLocked is handleChange for a caller that holds objectsMu.
func (c *ExternalResourceCollector) changeLocked(obj *unstructured.Unstructured, eventType EventType) {
	if !c.inScope(obj.GetNamespace()) {
		return
	}

	uid := string(obj.GetUID())
	state, known := c.objects[uid]
	if !known {
		state = &externalObjectState{}
		c.objects[uid] = state
	}
	state.current = obj
	state.changed = true
	if known && c.now().Sub(state.lastSent) < externalResourceMinSendInterval {
		return
	}
	c.sendIfChanged(state, eventType)
}

// inScope reports whether objects of a namespace may be collected. The empty
// namespace is that of a cluster-scoped object.
func (c *ExternalResourceCollector) inScope(namespace string) bool {
	if namespace == "" {
		return true
	}
	if slices.Contains(c.excludedNamespaces, namespace) {
		return false
	}
	return len(c.namespaces) == 0 ||
		slices.Contains(c.namespaces, metav1.NamespaceAll) ||
		slices.Contains(c.namespaces, namespace)
}

// flushPending sends the held-back updates whose interval has passed, and every
// object not sent for externalResourceResendInterval.
func (c *ExternalResourceCollector) flushPending() {
	c.objectsMu.Lock()
	defer c.objectsMu.Unlock()

	for _, state := range c.objects {
		age := c.now().Sub(state.lastSent)
		if (state.changed && age >= externalResourceMinSendInterval) || age >= externalResourceResendInterval {
			c.sendIfChanged(state, EventTypeUpdate)
		}
	}
}

// sendIfChanged sends the current object unless its content was already sent
// within externalResourceResendInterval. The caller holds objectsMu.
func (c *ExternalResourceCollector) sendIfChanged(state *externalObjectState, eventType EventType) {
	obj := state.current
	state.changed = false
	payload, hash, err := externalResourcePayload(obj)
	if err != nil {
		c.logger.Error(err, "Failed to prepare external resource", "key", externalResourceKey(obj))
		return
	}
	if state.sentHash == hash && c.now().Sub(state.lastSent) < externalResourceResendInterval {
		return
	}
	state.sentHash = hash
	state.lastSent = c.now()
	c.send(obj, payload, eventType)
}

func (c *ExternalResourceCollector) handleDelete(obj interface{}) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok || !c.inScope(u.GetNamespace()) {
		return
	}

	c.objectsMu.Lock()
	defer c.objectsMu.Unlock()
	delete(c.objects, string(u.GetUID()))
	payload, _, err := externalResourcePayload(u)
	if err != nil {
		c.logger.Error(err, "Failed to prepare external resource", "key", externalResourceKey(u))
		return
	}
	c.send(u, payload, EventTypeDelete)
}

func (c *ExternalResourceCollector) send(
	obj *unstructured.Unstructured,
	payload json.RawMessage,
	eventType EventType,
) {
	c.chanMu.RLock()
	defer c.chanMu.RUnlock()
	if c.stopped {
		return
	}
	select {
	case c.batchChan <- CollectedResource{
		ResourceType: ExternalResource,
		Object:       payload,
		Timestamp:    c.now(),
		EventType:    eventType,
		Key:          externalResourceKey(obj),
	}:
	case <-c.stopCh:
	}
}

func externalResourceKey(obj *unstructured.Unstructured) string {
	gvk := obj.GroupVersionKind()
	return strings.Join([]string{gvk.Group, gvk.Kind, obj.GetNamespace(), obj.GetName()}, "/")
}

// externalResourcePayload returns the wire payload for obj and a hash of its
// content. The hash ignores resourceVersion, which moves on every write. The
// payload is already JSON so that the transport sends it as it is: decoding it
// again would round integers above 2^53.
func externalResourcePayload(obj *unstructured.Unstructured) (json.RawMessage, [sha256.Size]byte, error) {
	clean := obj.DeepCopy()
	redactExternalResource(clean.Object)

	resourceVersion := clean.GetResourceVersion()
	unstructured.RemoveNestedField(clean.Object, "metadata", "resourceVersion")
	content, err := json.Marshal(clean.Object)
	if err != nil {
		return nil, [sha256.Size]byte{}, fmt.Errorf("marshalling object: %w", err)
	}
	clean.SetResourceVersion(resourceVersion)

	object := clean.Object
	truncated := len(content) > maxExternalResourceBytes
	if truncated {
		object = map[string]interface{}{
			"apiVersion": object["apiVersion"],
			"kind":       object["kind"],
			"metadata":   object["metadata"],
		}
	}
	payload, err := json.Marshal(map[string]interface{}{"object": object, "truncated": truncated})
	if err != nil {
		return nil, [sha256.Size]byte{}, fmt.Errorf("marshalling payload: %w", err)
	}
	return payload, sha256.Sum256(content), nil
}

// Stop shuts down the collector. It is safe to call more than once.
func (c *ExternalResourceCollector) Stop() error {
	c.stopOnce.Do(func() {
		c.logger.Info("Stopping external resource collector")
		// Releases any sender parked on a full batchChan, so that the write lock
		// below can be taken.
		close(c.stopCh)

		c.watchesMu.Lock()
		for key, watch := range c.watches {
			close(watch.stopCh)
			delete(c.watches, key)
		}
		c.watchesMu.Unlock()

		c.chanMu.Lock()
		c.stopped = true
		close(c.batchChan)
		c.chanMu.Unlock()

		c.batcher.stop()
	})
	return nil
}

// GetResourceChannel returns the output channel for batched resources.
func (c *ExternalResourceCollector) GetResourceChannel() <-chan []CollectedResource {
	return c.resourceChan
}

// GetType returns the string key used to identify this collector.
func (c *ExternalResourceCollector) GetType() string {
	return ExternalResource.String()
}

// IsAvailable reports whether any of the collector's groups serves a kind.
func (c *ExternalResourceCollector) IsAvailable(_ context.Context) bool {
	kinds, _, err := c.discover()
	return err == nil && len(kinds) > 0
}

// AddResource manually adds an object to be processed by the collector.
func (c *ExternalResourceCollector) AddResource(resource interface{}) error {
	obj, ok := resource.(*unstructured.Unstructured)
	if !ok {
		return fmt.Errorf("expected *unstructured.Unstructured, got %T", resource)
	}
	c.handleChange(obj, EventTypeAdd)
	return nil
}
