// internal/collector/kyverno_policy_collector.go
package collector

import (
	"context"
	"fmt"
	"sort"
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

var (
	kyvernoPolicyGVR = schema.GroupVersionResource{
		Group:    "kyverno.io",
		Version:  "v1",
		Resource: "policies",
	}
	kyvernoClusterPolicyGVR = schema.GroupVersionResource{
		Group:    "kyverno.io",
		Version:  "v1",
		Resource: "clusterpolicies",
	}
)

const (
	// kyvernoCELPolicyGroup is the apiGroup of Kyverno's CEL policy kinds
	// (Kyverno 1.14+). Their served version moves between releases
	// (v1alpha1 -> v1beta1 -> v1), so it is resolved through discovery
	// rather than pinned.
	kyvernoCELPolicyGroup = "policies.kyverno.io"

	// kyvernoCELDiscoveryInterval is how often the collector re-runs discovery
	// for CEL policy kinds, so a Kyverno upgrade that adds kinds (1.15 added
	// MutatingPolicy, 1.16 the Namespaced* variants) is picked up without an
	// operator restart. Matches the Gatekeeper constraint collector.
	kyvernoCELDiscoveryInterval = 5 * time.Minute

	// kyvernoPolicySyncTimeout bounds each wait for informer caches to sync.
	kyvernoPolicySyncTimeout = 30 * time.Second
)

// kyvernoCELPolicyKinds is the allow-list of policies.kyverno.io kinds this
// collector watches. The group also serves PolicyException, which is not a
// policy and is deliberately absent.
var kyvernoCELPolicyKinds = map[string]bool{
	"ValidatingPolicy":                true,
	"NamespacedValidatingPolicy":      true,
	"MutatingPolicy":                  true,
	"NamespacedMutatingPolicy":        true,
	"ImageValidatingPolicy":           true,
	"NamespacedImageValidatingPolicy": true,
	"GeneratingPolicy":                true,
	"NamespacedGeneratingPolicy":      true,
	"DeletingPolicy":                  true,
	"NamespacedDeletingPolicy":        true,
}

// kyvernoCELPolicyResource is one CEL policy kind as the API server serves it.
type kyvernoCELPolicyResource struct {
	Kind       string
	GVR        schema.GroupVersionResource
	Namespaced bool
}

// discoverKyvernoCELPolicies resolves every allow-listed policies.kyverno.io
// kind to the version the API server serves it at. The group's preferred
// version wins; a kind the preferred version does not serve falls back to the
// next version discovery lists, since Kyverno has shipped releases where the
// kinds of one group are not all served at the same versions. A version whose
// resource list cannot be read is skipped rather than failing the others. The
// result is sorted by kind and is empty (with a nil error) when the group is
// not installed.
func discoverKyvernoCELPolicies(dc discovery.DiscoveryInterface) ([]kyvernoCELPolicyResource, error) {
	if dc == nil {
		return nil, nil
	}
	groups, err := dc.ServerGroups()
	if err != nil {
		return nil, fmt.Errorf("listing API groups: %w", err)
	}

	var versions []string
	for _, g := range groups.Groups {
		if g.Name != kyvernoCELPolicyGroup {
			continue
		}
		if g.PreferredVersion.Version != "" {
			versions = append(versions, g.PreferredVersion.Version)
		}
		for _, v := range g.Versions {
			if v.Version != g.PreferredVersion.Version {
				versions = append(versions, v.Version)
			}
		}
	}

	found := map[string]kyvernoCELPolicyResource{}
	for _, version := range versions {
		gv := schema.GroupVersion{Group: kyvernoCELPolicyGroup, Version: version}
		list, err := dc.ServerResourcesForGroupVersion(gv.String())
		if err != nil || list == nil {
			continue
		}
		for _, r := range list.APIResources {
			// Skip subresources (validatingpolicies/status).
			if strings.Contains(r.Name, "/") || !kyvernoCELPolicyKinds[r.Kind] {
				continue
			}
			if _, ok := found[r.Kind]; ok {
				continue
			}
			found[r.Kind] = kyvernoCELPolicyResource{
				Kind:       r.Kind,
				GVR:        gv.WithResource(r.Name),
				Namespaced: r.Namespaced,
			}
		}
	}

	out := make([]kyvernoCELPolicyResource, 0, len(found))
	for _, r := range found {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out, nil
}

// KyvernoPolicyCollector watches Kyverno policies and emits them as
// RESOURCE_TYPE_KYVERNO_POLICY: the kyverno.io/v1 Policy (namespaced) and
// ClusterPolicy (cluster-scoped), and the policies.kyverno.io CEL kinds
// (ValidatingPolicy, MutatingPolicy, ImageValidatingPolicy, GeneratingPolicy,
// DeletingPolicy and their Namespaced* variants). The payload kind field
// discriminates; dakr keeps every kind in one table.
type KyvernoPolicyCollector struct {
	dynamicClient   dynamic.Interface
	discoveryClient discovery.DiscoveryInterface
	batchChan       chan CollectedResource
	resourceChan    chan []CollectedResource
	batcher         *ResourcesBatcher
	stopCh          chan struct{}
	namespaces      []string
	logger          logr.Logger
	telemetryLogger telemetry_logger.Logger
	mu              sync.Mutex
	// chanMu guards batchChan against the send-after-close shutdown race:
	// informer callbacks RLock around sends, Stop write-locks before closing.
	chanMu  sync.RWMutex
	stopped bool

	// namespacedFactory and clusterFactory are created in Start; the CEL
	// re-discovery loop adds informers to them.
	namespacedFactory dynamicinformer.DynamicSharedInformerFactory
	clusterFactory    dynamicinformer.DynamicSharedInformerFactory

	// watchedCELKinds tracks which CEL policy kinds already have an informer,
	// keyed by kind so a later preferred-version change does not start a
	// second informer for the same objects.
	watchedCELKinds   map[string]bool
	watchedCELKindsMu sync.Mutex

	// syncTimeout bounds each cache-sync wait; tests shorten it.
	syncTimeout time.Duration
}

// NewKyvernoPolicyCollector creates a new collector for Kyverno policies. A
// nil discoveryClient disables the policies.kyverno.io CEL kinds.
func NewKyvernoPolicyCollector(
	dynamicClient dynamic.Interface,
	discoveryClient discovery.DiscoveryInterface,
	namespaces []string,
	maxBatchSize int,
	maxBatchTime time.Duration,
	logger logr.Logger,
	telemetryLogger telemetry_logger.Logger,
) *KyvernoPolicyCollector {
	batchChan := make(chan CollectedResource, 100)
	resourceChan := make(chan []CollectedResource, 100)
	batcher := NewResourcesBatcher(maxBatchSize, maxBatchTime, batchChan, resourceChan, logger)

	return &KyvernoPolicyCollector{
		dynamicClient:   dynamicClient,
		discoveryClient: discoveryClient,
		batchChan:       batchChan,
		resourceChan:    resourceChan,
		batcher:         batcher,
		stopCh:          make(chan struct{}),
		namespaces:      namespaces,
		logger:          logger.WithName("kyverno-policy-collector"),
		telemetryLogger: telemetryLogger,
		watchedCELKinds: make(map[string]bool),
		syncTimeout:     kyvernoPolicySyncTimeout,
	}
}

// Start begins watching Kyverno policies of both API groups.
func (c *KyvernoPolicyCollector) Start(ctx context.Context) error {
	c.logger.Info("Starting Kyverno policy collector", "namespaces", c.namespaces)

	v1Available := c.kyvernoV1Available(ctx)
	celResources, err := discoverKyvernoCELPolicies(c.discoveryClient)
	if err != nil {
		c.logger.V(4).Info("Kyverno CEL policy discovery failed", "error", err)
	}

	// If neither group is installed, skip silently.
	if !v1Available && len(celResources) == 0 {
		c.logger.V(4).Info("Kyverno CRDs not available, skipping")
		return nil
	}

	// Namespaced policies honor the single-namespace target configuration;
	// cluster-scoped policies always use an unfiltered factory.
	targetNamespace := ""
	if len(c.namespaces) == 1 && c.namespaces[0] != "" {
		targetNamespace = c.namespaces[0]
	}
	c.namespacedFactory = dynamicinformer.NewFilteredDynamicSharedInformerFactory(
		c.dynamicClient, 0, targetNamespace, nil,
	)
	c.clusterFactory = dynamicinformer.NewFilteredDynamicSharedInformerFactory(
		c.dynamicClient, 0, "", nil,
	)

	if v1Available {
		informersToStart := []struct {
			name     string
			informer cache.SharedIndexInformer
		}{
			{"policies", c.namespacedFactory.ForResource(kyvernoPolicyGVR).Informer()},
			{"clusterpolicies", c.clusterFactory.ForResource(kyvernoClusterPolicyGVR).Informer()},
		}
		syncFuncs := make([]cache.InformerSynced, 0, len(informersToStart))
		for _, entry := range informersToStart {
			if err := c.wireInformer(entry.name, entry.informer); err != nil {
				return err
			}
			syncFuncs = append(syncFuncs, entry.informer.HasSynced)
		}
		if err := c.startAndSync(ctx, syncFuncs); err != nil {
			return err
		}
	}

	if err := c.watchCELPolicies(ctx, celResources); err != nil {
		// The kyverno.io informers are already running and synced: a CEL kind
		// that cannot be listed (RBAC without policies.kyverno.io, a broken
		// CRD) must not take the working Policy/ClusterPolicy collection down
		// with it. Its informer keeps retrying the list on its own and emits
		// once it succeeds. Without kyverno.io there is nothing else to keep,
		// so fail and let the controller retry the collector.
		if !v1Available {
			return err
		}
		c.logger.Error(err, "Kyverno CEL policy kinds not synced; continuing with kyverno.io policies")
	}

	c.logger.Info("Kyverno policy informers started and synced",
		"kyvernoV1", v1Available, "celKinds", len(celResources))
	c.batcher.start()

	stopCh := c.stopCh
	go func() {
		ticker := time.NewTicker(kyvernoCELDiscoveryInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				resources, err := discoverKyvernoCELPolicies(c.discoveryClient)
				if err != nil {
					c.logger.V(4).Info("Kyverno CEL policy re-discovery failed", "error", err)
					continue
				}
				if err := c.watchCELPolicies(ctx, resources); err != nil {
					c.logger.Error(err, "Failed to watch newly discovered Kyverno CEL policy kinds")
				}
			case <-ctx.Done():
				c.Stop() //nolint:errcheck
				return
			case <-stopCh:
				return
			}
		}
	}()

	return nil
}

// wireInformer installs the metadata transform and the shared event handler.
func (c *KyvernoPolicyCollector) wireInformer(name string, informer cache.SharedIndexInformer) error {
	if err := informer.SetTransform(StripMetadataTransform); err != nil {
		return fmt.Errorf("failed to set %s informer transform: %w", name, err)
	}
	if _, err := informer.AddEventHandler(c.eventHandler()); err != nil {
		return fmt.Errorf("failed to add event handler for %s: %w", name, err)
	}
	return nil
}

// startAndSync launches any informer not yet running on either factory and
// waits for the given ones to sync.
func (c *KyvernoPolicyCollector) startAndSync(ctx context.Context, syncFuncs []cache.InformerSynced) error {
	if len(syncFuncs) == 0 {
		return nil
	}
	// Start is idempotent: it only launches informers not yet running.
	c.namespacedFactory.Start(c.stopCh)
	c.clusterFactory.Start(c.stopCh)

	timeout := c.syncTimeout
	if timeout <= 0 {
		timeout = kyvernoPolicySyncTimeout
	}
	syncCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if !cache.WaitForCacheSync(syncCtx.Done(), syncFuncs...) {
		return fmt.Errorf("timeout waiting for Kyverno policy caches to sync")
	}
	return nil
}

// watchCELPolicies registers an informer for every discovered CEL policy kind
// not yet watched.
func (c *KyvernoPolicyCollector) watchCELPolicies(ctx context.Context, resources []kyvernoCELPolicyResource) error {
	syncFuncs := []cache.InformerSynced{}
	for _, r := range resources {
		c.watchedCELKindsMu.Lock()
		alreadyWatched := c.watchedCELKinds[r.Kind]
		c.watchedCELKindsMu.Unlock()
		if alreadyWatched {
			continue
		}

		factory := c.clusterFactory
		if r.Namespaced {
			factory = c.namespacedFactory
		}
		informer := factory.ForResource(r.GVR).Informer()
		if err := c.wireInformer(r.GVR.Resource, informer); err != nil {
			return err
		}
		// Mark watched only after the informer is fully wired, so an error
		// above leaves the kind for the re-discovery loop to retry.
		c.watchedCELKindsMu.Lock()
		c.watchedCELKinds[r.Kind] = true
		c.watchedCELKindsMu.Unlock()
		syncFuncs = append(syncFuncs, informer.HasSynced)
		c.logger.Info("Watching Kyverno CEL policy kind", "kind", r.Kind, "groupVersion", r.GVR.GroupVersion().String())
	}
	return c.startAndSync(ctx, syncFuncs)
}

// eventHandler builds the shared informer callbacks for every policy kind.
func (c *KyvernoPolicyCollector) eventHandler() cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if u, ok := obj.(*unstructured.Unstructured); ok {
				c.handlePolicyEvent(u, EventTypeAdd)
			}
		},
		UpdateFunc: func(_, newObj interface{}) {
			if u, ok := newObj.(*unstructured.Unstructured); ok {
				c.handlePolicyEvent(u, EventTypeUpdate)
			}
		},
		DeleteFunc: func(obj interface{}) {
			u, ok := obj.(*unstructured.Unstructured)
			if !ok {
				if tombstone, ok2 := obj.(cache.DeletedFinalStateUnknown); ok2 {
					u, ok = tombstone.Obj.(*unstructured.Unstructured)
				}
			}
			if ok {
				c.handlePolicyEvent(u, EventTypeDelete)
			}
		},
	}
}

// handlePolicyEvent processes a Kyverno policy event.
func (c *KyvernoPolicyCollector) handlePolicyEvent(obj *unstructured.Unstructured, eventType EventType) {
	key := obj.GetName()
	if ns := obj.GetNamespace(); ns != "" {
		key = fmt.Sprintf("%s/%s", ns, obj.GetName())
	}

	c.chanMu.RLock()
	defer c.chanMu.RUnlock()
	if c.stopped {
		return
	}

	c.batchChan <- CollectedResource{
		ResourceType: KyvernoPolicy,
		Object:       c.processPolicy(obj),
		Timestamp:    time.Now(),
		EventType:    eventType,
		Key:          key,
	}
}

// processPolicy extracts the fields dakr ingests from a Kyverno policy of
// either API group. CEL kinds map their own spec shape onto the same fields;
// see processCELPolicy.
func (c *KyvernoPolicyCollector) processPolicy(obj *unstructured.Unstructured) map[string]interface{} {
	kind := obj.GetKind()
	if kyvernoCELPolicyKinds[kind] {
		return c.processCELPolicy(obj)
	}
	if kind == "" {
		// Informer objects usually carry kind, but derive it from scope as a fallback.
		if obj.GetNamespace() != "" {
			kind = "Policy"
		} else {
			kind = "ClusterPolicy"
		}
	}

	ruleNames := []string{}
	rules, _, _ := unstructured.NestedSlice(obj.Object, "spec", "rules")
	// Kyverno 1.13 moved validationFailureAction from the policy spec to the
	// rule-level validate.failureAction field; read both, rule-level wins.
	failureAction, _, _ := unstructured.NestedString(obj.Object, "spec", "validationFailureAction")
	for _, r := range rules {
		rule, ok := r.(map[string]interface{})
		if !ok {
			continue
		}
		if name, ok := rule["name"].(string); ok {
			ruleNames = append(ruleNames, name)
		}
		if ruleAction, found, _ := unstructured.NestedString(rule, "validate", "failureAction"); found {
			failureAction = ruleAction
		}
	}

	background := true
	if b, found, _ := unstructured.NestedBool(obj.Object, "spec", "background"); found {
		background = b
	}

	apiVersion := obj.GetAPIVersion()
	if apiVersion == "" {
		apiVersion = kyvernoPolicyGVR.GroupVersion().String()
	}

	return kyvernoPolicyPayload(obj, kind, apiVersion, background, failureAction, len(ruleNames), ruleNames)
}

// processCELPolicy maps a policies.kyverno.io policy onto the kyverno.io
// payload fields. CEL policies have no named rules, so ruleNames is empty and
// ruleCount counts the kind's CEL entries:
//
//	(Namespaced)ValidatingPolicy, ImageValidatingPolicy  spec.validations
//	(Namespaced)MutatingPolicy                           spec.mutations
//	(Namespaced)GeneratingPolicy                         spec.generate
//	(Namespaced)DeletingPolicy                           spec.conditions
//
// validationFailureAction carries spec.validationActions (Deny, Audit, Warn),
// comma-joined, for the two validating kinds and is empty for the others.
// background answers "does the policy act on existing resources outside
// admission", read from the kind's own switch with the CRD's default:
// evaluation.background.enabled (default true) for validating and mutating
// kinds, evaluation.generateExisting.enabled (default false) for generating
// kinds, and always true for deleting kinds, which only run on their schedule.
func (c *KyvernoPolicyCollector) processCELPolicy(obj *unstructured.Unstructured) map[string]interface{} {
	kind := obj.GetKind()
	baseKind := strings.TrimPrefix(kind, "Namespaced")

	var entriesField string
	background := true
	backgroundPath := []string{"spec", "evaluation", "background", "enabled"}
	switch baseKind {
	case "ValidatingPolicy", "ImageValidatingPolicy":
		entriesField = "validations"
	case "MutatingPolicy":
		entriesField = "mutations"
	case "GeneratingPolicy":
		entriesField = "generate"
		background = false
		backgroundPath = []string{"spec", "evaluation", "generateExisting", "enabled"}
	case "DeletingPolicy":
		entriesField = "conditions"
		backgroundPath = nil
	}
	if backgroundPath != nil {
		if b, found, _ := unstructured.NestedBool(obj.Object, backgroundPath...); found {
			background = b
		}
	}

	entries, _, _ := unstructured.NestedSlice(obj.Object, "spec", entriesField)

	actions := ""
	if baseKind == "ValidatingPolicy" || baseKind == "ImageValidatingPolicy" {
		list, _, _ := unstructured.NestedStringSlice(obj.Object, "spec", "validationActions")
		actions = strings.Join(list, ", ")
	}

	return kyvernoPolicyPayload(obj, kind, obj.GetAPIVersion(), background, actions, len(entries), []string{})
}

// kyvernoPolicyPayload builds the RESOURCE_TYPE_KYVERNO_POLICY wire payload
// dakr's ProcessedKyvernoPolicy decodes.
func kyvernoPolicyPayload(
	obj *unstructured.Unstructured,
	kind, apiVersion string,
	background bool,
	failureAction string,
	ruleCount int,
	ruleNames []string,
) map[string]interface{} {
	return map[string]interface{}{
		"kind":                    kind,
		"apiVersion":              apiVersion,
		"name":                    obj.GetName(),
		"namespace":               obj.GetNamespace(),
		"uid":                     string(obj.GetUID()),
		"labels":                  obj.GetLabels(),
		"annotations":             obj.GetAnnotations(),
		"creationTimestamp":       obj.GetCreationTimestamp().Format(time.RFC3339),
		"background":              background,
		"validationFailureAction": failureAction,
		"ruleCount":               ruleCount,
		"ruleNames":               ruleNames,
		"raw":                     obj.Object,
	}
}

// Stop shuts down the collector.
func (c *KyvernoPolicyCollector) Stop() error {
	c.logger.Info("Stopping Kyverno policy collector")
	c.mu.Lock()
	defer c.mu.Unlock()

	select {
	case <-c.stopCh:
	default:
		close(c.stopCh)
	}
	c.chanMu.Lock()
	if !c.stopped {
		c.stopped = true
		close(c.batchChan)
	}
	c.chanMu.Unlock()
	if c.batcher != nil {
		c.batcher.stop()
	}
	return nil
}

// GetResourceChannel returns the output channel for batched resources.
func (c *KyvernoPolicyCollector) GetResourceChannel() <-chan []CollectedResource {
	return c.resourceChan
}

// GetType returns the string key used to identify this collector.
func (c *KyvernoPolicyCollector) GetType() string {
	return KyvernoPolicy.String()
}

// IsAvailable returns true when either Kyverno policy API is served: the
// kyverno.io ClusterPolicy CRD, or any policies.kyverno.io CEL policy kind.
func (c *KyvernoPolicyCollector) IsAvailable(ctx context.Context) bool {
	if c.kyvernoV1Available(ctx) {
		return true
	}
	celResources, err := discoverKyvernoCELPolicies(c.discoveryClient)
	return err == nil && len(celResources) > 0
}

// kyvernoV1Available reports whether the kyverno.io ClusterPolicy CRD exists.
func (c *KyvernoPolicyCollector) kyvernoV1Available(ctx context.Context) bool {
	_, err := c.dynamicClient.Resource(kyvernoClusterPolicyGVR).List(ctx, metav1.ListOptions{Limit: 1})
	return err == nil
}

// AddResource implements ResourceCollector for manual injection (used in tests).
func (c *KyvernoPolicyCollector) AddResource(resource interface{}) error {
	obj, ok := resource.(*unstructured.Unstructured)
	if !ok {
		return fmt.Errorf("expected *unstructured.Unstructured, got %T", resource)
	}
	c.handlePolicyEvent(obj, EventTypeAdd)
	return nil
}
