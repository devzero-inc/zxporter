package collector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

const testExternalGroup = "tuning.example.com"

var watchable = metav1.Verbs{"get", "list", "watch"}

type externalHarness struct {
	*ExternalResourceCollector
	discovery *discoveryfake.FakeDiscovery
	client    *dynamicfake.FakeDynamicClient
	clock     time.Time
}

func newExternalHarness(t *testing.T, objects ...runtime.Object) *externalHarness {
	t.Helper()
	listKinds := map[schema.GroupVersionResource]string{}
	for _, version := range []string{"v1", "v2"} {
		for resource, kind := range map[string]string{"policies": "PolicyList", "plans": "PlanList"} {
			listKinds[schema.GroupVersionResource{Group: testExternalGroup, Version: version, Resource: resource}] = kind
		}
	}
	h := &externalHarness{
		discovery: &discoveryfake.FakeDiscovery{Fake: &clienttesting.Fake{}},
		client:    dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, objects...),
		clock:     time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC),
	}
	h.ExternalResourceCollector = NewExternalResourceCollector(
		h.client, h.discovery, nil, nil, 10, time.Second, logr.Discard(), nil)
	h.groups = []string{testExternalGroup}
	h.now = func() time.Time { return h.clock }
	t.Cleanup(func() {
		h.watchesMu.Lock()
		defer h.watchesMu.Unlock()
		for _, w := range h.watches {
			close(w.stopCh)
		}
	})
	return h
}

func (h *externalHarness) serve(version string, resources ...string) {
	list := &metav1.APIResourceList{GroupVersion: testExternalGroup + "/" + version}
	for _, r := range resources {
		list.APIResources = append(list.APIResources, metav1.APIResource{
			Name: r, Kind: map[string]string{"policies": "Policy", "plans": "Plan"}[r], Verbs: watchable,
		})
	}
	h.discovery.Resources = []*metav1.APIResourceList{list}
}

func (h *externalHarness) watched() []string {
	h.watchesMu.Lock()
	defer h.watchesMu.Unlock()
	out := []string{}
	for _, w := range h.watches {
		out = append(out, w.gvr.Version+"/"+w.gvr.Resource)
	}
	return out
}

func (h *externalHarness) next(t *testing.T) CollectedResource {
	t.Helper()
	select {
	case r := <-h.batchChan:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("expected a resource to be sent")
		return CollectedResource{}
	}
}

func externalObject(name, resourceVersion string, body map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{}}
	for k, v := range body {
		u.Object[k] = v
	}
	u.SetAPIVersion(testExternalGroup + "/v1")
	u.SetKind("Policy")
	u.SetNamespace("apps")
	u.SetName(name)
	u.SetUID(types.UID("uid-" + name))
	u.SetResourceVersion(resourceVersion)
	return u
}

func withMode(resourceVersion, mode string) *unstructured.Unstructured {
	return externalObject("a", resourceVersion, map[string]interface{}{"spec": map[string]interface{}{"mode": mode}})
}

// sentPayload decodes what goes on the wire, integers as int64.
func sentPayload(t *testing.T, r CollectedResource) (object map[string]interface{}, truncated bool) {
	t.Helper()
	var payload map[string]interface{}
	require.NoError(t, utiljson.Unmarshal(r.Object.(json.RawMessage), &payload))
	return payload["object"].(map[string]interface{}), payload["truncated"].(bool)
}

func sentMode(t *testing.T, r CollectedResource) string {
	t.Helper()
	object, _ := sentPayload(t, r)
	mode, _, err := unstructured.NestedString(object, "spec", "mode")
	require.NoError(t, err)
	return mode
}

func TestExternalResourceCollector_SendsTheWholeObject(t *testing.T) {
	h := newExternalHarness(t)
	obj := externalObject("a", "7", map[string]interface{}{
		"spec":   map[string]interface{}{"Mixed": map[string]interface{}{"cpu": 1.5, "bytes": int64(9007199254740993)}},
		"status": map[string]interface{}{"phase": "Ready"},
		"extra":  []interface{}{"outside spec and status"},
	})
	h.handleChange(obj, EventTypeAdd)

	sent := h.next(t)
	assert.Equal(t, ExternalResource, sent.ResourceType)
	assert.Equal(t, EventTypeAdd, sent.EventType)
	assert.Equal(t, "tuning.example.com/Policy/apps/a", sent.Key)
	object, truncated := sentPayload(t, sent)
	assert.Equal(t, obj.Object, object)
	assert.False(t, truncated)
}

func TestExternalResourceCollector_LimitsUpdatesPerObject(t *testing.T) {
	h := newExternalHarness(t)
	h.handleChange(withMode("1", "one"), EventTypeAdd)
	require.Equal(t, "one", sentMode(t, h.next(t)))

	h.handleChange(withMode("2", "two"), EventTypeUpdate)
	h.handleChange(withMode("3", "three"), EventTypeUpdate)
	h.flushPending()
	require.Empty(t, h.batchChan, "updates inside the interval are held back")

	h.clock = h.clock.Add(externalResourceMinSendInterval)
	h.flushPending()
	sent := h.next(t)
	assert.Equal(t, "three", sentMode(t, sent), "only the newest state is sent")
	assert.Equal(t, EventTypeUpdate, sent.EventType)

	h.clock = h.clock.Add(externalResourceMinSendInterval)
	h.flushPending()
	assert.Empty(t, h.batchChan, "a held-back update is sent once")
}

func TestExternalResourceCollector_SkipsAnUpdateThatOnlyMovesResourceVersion(t *testing.T) {
	h := newExternalHarness(t)
	h.handleChange(withMode("1", "one"), EventTypeAdd)
	h.next(t)

	h.clock = h.clock.Add(externalResourceMinSendInterval)
	h.handleChange(withMode("2", "one"), EventTypeUpdate)
	assert.Empty(t, h.batchChan)

	h.handleChange(withMode("3", "two"), EventTypeUpdate)
	assert.Equal(t, "two", sentMode(t, h.next(t)), "the skipped update must not start a new interval")
}

func TestExternalResourceCollector_ResendsAnUnchangedObjectOnceADay(t *testing.T) {
	h := newExternalHarness(t)
	h.handleChange(withMode("1", "one"), EventTypeAdd)
	h.next(t)

	h.clock = h.clock.Add(externalResourceResendInterval - time.Minute)
	h.flushPending()
	require.Empty(t, h.batchChan)

	h.clock = h.clock.Add(time.Minute)
	h.flushPending()
	assert.Equal(t, "one", sentMode(t, h.next(t)))
	h.flushPending()
	assert.Empty(t, h.batchChan)
}

func TestExternalResourceCollector_StaysInsideTheConfiguredNamespaces(t *testing.T) {
	for name, tc := range map[string]struct {
		target, excluded []string
		want             []string
	}{
		"no limits":             {want: []string{"", "a", "b", "c"}},
		"two targets":           {target: []string{"a", "b"}, want: []string{"", "a", "b"}},
		"excluded":              {excluded: []string{"b"}, want: []string{"", "a", "c"}},
		"targeted and excluded": {target: []string{"a", "b"}, excluded: []string{"b"}, want: []string{"", "a"}},
		"all namespaces":        {target: []string{""}, want: []string{"", "a", "b", "c"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newExternalHarness(t)
			h.namespaces, h.excludedNamespaces = tc.target, tc.excluded
			added, deleted := []string{}, []string{}
			for _, ns := range []string{"", "a", "b", "c"} {
				obj := externalObject("in-"+ns, "1", nil)
				obj.SetNamespace(ns)
				h.handleChange(obj, EventTypeAdd)
				h.handleDelete(obj)
			}
			for len(h.batchChan) > 0 {
				r := h.next(t)
				ns := strings.Split(r.Key, "/")[2]
				if r.EventType == EventTypeDelete {
					deleted = append(deleted, ns)
				} else {
					added = append(added, ns)
				}
			}
			assert.Equal(t, tc.want, added)
			assert.Equal(t, tc.want, deleted)
		})
	}
}

func TestExternalResourceCollector_DeleteDropsTheHeldBackUpdate(t *testing.T) {
	h := newExternalHarness(t)
	h.handleChange(withMode("1", "one"), EventTypeAdd)
	h.next(t)
	h.handleChange(withMode("2", "two"), EventTypeUpdate)
	h.handleDelete(withMode("3", "two"))
	assert.Equal(t, EventTypeDelete, h.next(t).EventType)

	h.clock = h.clock.Add(externalResourceMinSendInterval)
	h.flushPending()
	assert.Empty(t, h.batchChan, "an update after the delete would bring the object back")
}

func TestExternalResourceCollector_SendsOnlyMetadataOverTheSizeCap(t *testing.T) {
	h := newExternalHarness(t)
	h.handleChange(withMode("1", strings.Repeat("x", maxExternalResourceBytes)), EventTypeAdd)

	object, truncated := sentPayload(t, h.next(t))
	assert.True(t, truncated)
	assert.NotContains(t, object, "spec")
	assert.Equal(t, "Policy", object["kind"])
	assert.Equal(t, "uid-a", object["metadata"].(map[string]interface{})["uid"])
}

func TestExternalResourceCollector_RedactsWithoutTouchingTheCachedObject(t *testing.T) {
	spec := func(env, patch, token string) map[string]interface{} {
		container := map[string]interface{}{"name": "app", "cpu": "250m"}
		if env != "" {
			container["env"] = []interface{}{map[string]interface{}{"name": "DB", "value": env}}
		}
		return map[string]interface{}{"spec": map[string]interface{}{
			"recommendation": []interface{}{container},
			"groups": []interface{}{map[string]interface{}{"operations": []interface{}{
				map[string]interface{}{"op": "add", "path": "/spec/containers/0", "value": patch},
				map[string]interface{}{"op": "remove", "path": "/spec/nodeName"},
			}}},
			"values": map[string]interface{}{"api_key": token, "clientSecret": token, "Authorization": token,
				"passwords": []interface{}{token}, "tokenEnabled": true, "replicas": int64(2)},
			"secretRef": map[string]interface{}{"name": "creds"},
			// A value that is not part of a patch operation is kept.
			"matcher": map[string]interface{}{"path": "team", "value": "core"},
		}}
	}
	h := newExternalHarness(t)
	obj := externalObject("a", "1", spec("hunter2", "hunter2", "hunter2"))
	h.handleChange(obj, EventTypeAdd)

	sent, _ := sentPayload(t, h.next(t))
	assert.Equal(t, externalObject("a", "1", spec("", redactedValue, redactedValue)).Object, sent)
	assert.Equal(t, externalObject("a", "1", spec("hunter2", "hunter2", "hunter2")).Object, obj.Object)
}

func TestRedactExternalResource_StringsByKeyAndURL(t *testing.T) {
	digest := strings.Repeat("0a", 32)
	const url = "postgres://app:hunter2@db:5432/x?sslmode=require"
	for _, tc := range []struct{ key, value, want string }{
		{"dsn", "host=db password=hunter2", redactedValue},
		{"DSN", "host=db password=hunter2", redactedValue},
		{"podsNumber", "3", "3"},
		{"auth", "aHVudGVyMg==", redactedValue},
		{"author", "team-core", "team-core"},
		{"basicAuth", "app:hunter2", redactedValue},
		{"bearer", "hunter2", redactedValue},
		{"session-cookie", "hunter2", redactedValue},
		{"connectionString", "Server=db;Pwd=hunter2", redactedValue},
		{"db_pwd", "hunter2", redactedValue},
		{"database", url, "postgres://" + redactedValue + "@db:5432/x?sslmode=require"},
		{"args", "--a=" + url + " --b=redis://:hunter2@cache", "--a=postgres://" + redactedValue + "@db:5432/x?sslmode=require --b=redis://" + redactedValue + "@cache"},
		{"username-only", "https://hunter2@example.com/x", "https://" + redactedValue + "@example.com/x"},
		{"no-second-part", "https://hunter2:@example.com", "https://" + redactedValue + "@example.com"},
		{"query", "https://api.example.com:443?owner=a@b.example", "https://api.example.com:443?owner=a@b.example"},
		{"fragment", "https://api.example.com:443#a@b.example", "https://api.example.com:443#a@b.example"},
		{"imageID", "docker-pullable://app:1@sha256:" + digest, "docker-pullable://app:1@sha256:" + digest},
		{"host-named-sha256", "https://hunter2@sha256:443", "https://" + redactedValue + "@sha256:443"},
		{"endpoint", "https://api.example.com:443/v1?owner=a@b.example", "https://api.example.com:443/v1?owner=a@b.example"},
		{"image", "registry:5000/app@sha256:abc", "registry:5000/app@sha256:abc"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			object := map[string]interface{}{"one": map[string]interface{}{tc.key: tc.value}, "list": []interface{}{tc.value}}
			redactExternalResource(object)
			assert.Equal(t, map[string]interface{}{tc.key: tc.want}, object["one"])
			if tc.want != redactedValue {
				assert.Equal(t, []interface{}{tc.want}, object["list"], "a URL is redacted in a list too")
			}
		})
	}
}

func TestRedactExternalResource_DropsWebhookCABundles(t *testing.T) {
	object := map[string]interface{}{"webhooks": []interface{}{map[string]interface{}{
		"name":         "pods.example.com",
		"clientConfig": map[string]interface{}{"caBundle": "LS0tLS1CRUdJTg==", "service": map[string]interface{}{"name": "hook"}},
	}}}
	redactExternalResource(object)
	assert.Equal(t, map[string]interface{}{"service": map[string]interface{}{"name": "hook"}},
		object["webhooks"].([]interface{})[0].(map[string]interface{})["clientConfig"])
}

func TestExternalResourceCollector_FollowsServedKinds(t *testing.T) {
	h := newExternalHarness(t, withMode("1", "one"))
	h.serve("v1", "policies", "policies/status")
	h.discovery.Resources = append(h.discovery.Resources, &metav1.APIResourceList{
		GroupVersion: "other.example.com/v1",
		APIResources: []metav1.APIResource{{Name: "others", Verbs: watchable}},
	})
	h.refreshWatches()
	assert.Equal(t, []string{"v1/policies"}, h.watched())
	assert.Equal(t, EventTypeAdd, h.next(t).EventType, "existing objects are sent")

	h.serve("v1", "policies", "plans")
	h.refreshWatches()
	assert.ElementsMatch(t, []string{"v1/policies", "v1/plans"}, h.watched(), "a kind installed later is picked up")

	h.discovery.Fake.PrependReactor("get", "group", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	h.serve("v1")
	h.refreshWatches()
	assert.Len(t, h.watched(), 2, "a failed discovery does not drop watches")
	h.discovery.Fake.ReactionChain = nil

	h.serve("v1", "plans")
	h.refreshWatches()
	assert.Equal(t, []string{"v1/plans"}, h.watched())
	assert.Equal(t, EventTypeDelete, h.next(t).EventType, "objects of a removed kind are deleted")

	h.serve("v2", "plans")
	h.refreshWatches()
	assert.Equal(t, []string{"v2/plans"}, h.watched(), "a version change replaces the watch")
}

func TestExternalResourceCollector_WatchesOnlyTheListedResourcesOfALimitedGroup(t *testing.T) {
	h := newExternalHarness(t)
	h.serve("v1", "policies", "plans")
	h.only = map[string][]string{testExternalGroup: {"plans"}}
	h.refreshWatches()
	assert.Equal(t, []string{"v1/plans"}, h.watched())
}

func TestExternalResourceCollector_WatchesAdmissionWebhooksAndPoliciesOnly(t *testing.T) {
	h := newExternalHarness(t)
	h.groups = externalResourceGroups
	h.only = externalResourceOnly
	h.discovery.Resources = []*metav1.APIResourceList{{
		GroupVersion: "admissionregistration.k8s.io/v1",
		APIResources: []metav1.APIResource{
			{Name: "mutatingwebhookconfigurations", Kind: "MutatingWebhookConfiguration", Verbs: watchable},
			{Name: "validatingwebhookconfigurations", Kind: "ValidatingWebhookConfiguration", Verbs: watchable},
			{Name: "validatingadmissionpolicies", Kind: "ValidatingAdmissionPolicy", Verbs: watchable},
			{Name: "validatingadmissionpolicybindings", Kind: "ValidatingAdmissionPolicyBinding", Verbs: watchable},
		},
	}, {
		GroupVersion: "admissionregistration.k8s.io/v1beta1",
		APIResources: []metav1.APIResource{
			{Name: "mutatingadmissionpolicies", Kind: "MutatingAdmissionPolicy", Verbs: watchable},
			{Name: "mutatingadmissionpolicybindings", Kind: "MutatingAdmissionPolicyBinding", Verbs: watchable},
		},
	}, {
		GroupVersion: "storage.k8s.io/v1",
		APIResources: []metav1.APIResource{{Name: "storageclasses", Kind: "StorageClass", Verbs: watchable}},
	}}
	kinds, _, err := h.discover()
	require.NoError(t, err)
	resources := []string{}
	for key := range kinds {
		resources = append(resources, key.Resource)
	}
	assert.ElementsMatch(t, []string{
		"mutatingwebhookconfigurations", "validatingwebhookconfigurations",
		"validatingadmissionpolicies", "validatingadmissionpolicybindings",
		"mutatingadmissionpolicies", "mutatingadmissionpolicybindings",
	}, resources, "a core group outside the list is not watched")
}

func TestExternalResourceCollector_ARemovedKindLeavesNoObjectBehind(t *testing.T) {
	h := newExternalHarness(t, withMode("1", "one"))
	h.serve("v1", "policies", "plans")
	h.refreshWatches()
	h.next(t)
	watch := h.watches[schema.GroupResource{Group: testExternalGroup, Resource: "policies"}]

	// Sent before, but gone from the informer's cache: its delete event was lost.
	h.handleChange(externalObject("lost", "1", nil), EventTypeAdd)
	h.next(t)
	plan := externalObject("plan", "1", nil)
	plan.SetKind("Plan")
	h.handleChange(plan, EventTypeAdd)
	h.next(t)

	h.serve("v1", "plans")
	h.refreshWatches()
	deleted := []string{}
	for range 2 {
		r := h.next(t)
		assert.Equal(t, EventTypeDelete, r.EventType)
		deleted = append(deleted, r.Key)
	}
	assert.ElementsMatch(t, []string{testExternalGroup + "/Policy/apps/a", testExternalGroup + "/Policy/apps/lost"}, deleted)

	h.handleWatchChange(watch, withMode("2", "late"), EventTypeUpdate)
	assert.Empty(t, h.batchChan, "a late event does not bring the object back")
	h.clock = h.clock.Add(externalResourceResendInterval)
	h.flushPending()
	assert.Equal(t, testExternalGroup+"/Plan/apps/plan", h.next(t).Key, "only the served kind is sent again")
	assert.Empty(t, h.batchChan)
}

// Fails under -race when one of the two paths does not take objectsMu.
func TestExternalResourceCollector_AddResourceIsSafeBesideAnInformer(t *testing.T) {
	h := newExternalHarness(t)
	const each = 40 // both fit in batchChan
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range each {
			h.handleWatchChange(&externalWatch{}, externalObject(fmt.Sprintf("informer-%d", i), "1", nil), EventTypeAdd)
		}
	}()
	for i := range each {
		assert.NoError(t, h.AddResource(externalObject(fmt.Sprintf("manual-%d", i), "1", nil)))
	}
	<-done
	assert.Len(t, h.batchChan, 2*each)
}

func TestExternalResourceCollector_IsAvailableOnlyWhenAGroupIsServed(t *testing.T) {
	h := newExternalHarness(t)
	assert.False(t, h.IsAvailable(context.Background()))
	h.serve("v1", "policies")
	assert.True(t, h.IsAvailable(context.Background()))
}

func TestExternalResourceCollector_StopReleasesABlockedSender(t *testing.T) {
	h := newExternalHarness(t)
	// The batcher is not running, so the sender parks once batchChan is full.
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		for i := range cap(h.batchChan) + 1 {
			h.handleChange(externalObject(fmt.Sprintf("obj-%d", i), "1", nil), EventTypeAdd)
		}
	}()
	require.Eventually(t, func() bool { return len(h.batchChan) == cap(h.batchChan) }, 5*time.Second, time.Millisecond)

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		assert.NoError(t, h.Stop())
		assert.NoError(t, h.Stop())
	}()
	for name, done := range map[string]chan struct{}{"Stop": stopped, "sender": sent} {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s is still blocked", name)
		}
	}
	assert.Error(t, h.Start(context.Background()), "a stopped collector cannot be restarted")
}
