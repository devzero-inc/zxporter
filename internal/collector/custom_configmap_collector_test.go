package collector

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	k8stesting "k8s.io/client-go/testing"
)

// customConfigMapHarness runs the collector's decisions against fake clients
// without its goroutines: process is what the worker calls.
type customConfigMapHarness struct {
	*CustomConfigMapCollector
	t      *testing.T
	client *fake.Clientset
	clock  time.Time
}

func newCustomConfigMapHarness(t *testing.T, rules string, objects ...runtime.Object) *customConfigMapHarness {
	t.Helper()
	h := &customConfigMapHarness{t: t, client: fake.NewClientset(objects...), clock: time.Now()}
	scheme := metadatafake.NewTestScheme()
	require.NoError(t, metav1.AddMetaToScheme(scheme))
	h.CustomConfigMapCollector = NewCustomConfigMapCollector(
		h.client, metadatafake.NewSimpleMetadataClient(scheme), mustRules(t, rules),
		10, 10*time.Millisecond, logr.Discard(), nil)
	h.now = func() time.Time { return h.clock }
	return h
}

// processed handles bots/a-config and returns what was sent for it.
func (h *customConfigMapHarness) processed() (time.Duration, []CollectedResource) {
	h.t.Helper()
	again, err := h.process(types.NamespacedName{Namespace: "bots", Name: "a-config"})
	require.NoError(h.t, err)
	var out []CollectedResource
	for len(h.batchChan) > 0 {
		out = append(out, <-h.batchChan)
	}
	return again, out
}

func (h *customConfigMapHarness) update(cm *corev1.ConfigMap) {
	h.t.Helper()
	_, err := h.client.CoreV1().ConfigMaps(cm.Namespace).Update(h.t.Context(), cm, metav1.UpdateOptions{})
	require.NoError(h.t, err)
}

func decodeCustomConfigMap(t *testing.T, r CollectedResource) CustomConfigMapPayload {
	t.Helper()
	raw, ok := r.Object.(json.RawMessage)
	require.True(t, ok, "the transport sends only a RawMessage unchanged, got %T", r.Object)
	var payload CustomConfigMapPayload
	require.NoError(t, json.Unmarshal(raw, &payload))
	return payload
}

func botsConfig(uid, content string) *corev1.ConfigMap {
	cm := configMap("bots", "a-config", map[string]string{"app": "bots"}, map[string]string{"c": content})
	cm.UID = types.UID(uid)
	return cm
}

const patternRule = `[{namespaces: [bots], namePattern: "*-config"}]`

func TestCustomConfigMapCollector_SendsThenHoldsBackThenResends(t *testing.T) {
	h := newCustomConfigMapHarness(t, patternRule, botsConfig("1", "max: 3"))

	again, out := h.processed()
	require.Len(t, out, 1)
	assert.Equal(t, CustomConfigMap, out[0].ResourceType)
	assert.Equal(t, EventTypeAdd, out[0].EventType)
	assert.Equal(t, "bots/a-config", out[0].Key)
	assert.Equal(t, map[string]interface{}{"c": map[string]interface{}{"max": 3.0}}, decodeCustomConfigMap(t, out[0]).Data)
	assert.Equal(t, customConfigMapResendInterval, again)

	// Unchanged: nothing until the daily resend.
	h.clock = h.clock.Add(time.Hour)
	again, out = h.processed()
	assert.Empty(t, out)
	assert.Equal(t, 23*time.Hour, again)
	h.clock = h.clock.Add(23 * time.Hour)
	_, out = h.processed()
	require.Len(t, out, 1)
	assert.Equal(t, EventTypeUpdate, out[0].EventType)

	// Changed a minute after a send: held back for the rest of the interval,
	// then sent in its newest state.
	h.clock = h.clock.Add(time.Minute)
	h.update(botsConfig("1", "max: 4"))
	again, out = h.processed()
	assert.Empty(t, out)
	assert.Equal(t, customConfigMapMinSendInterval-time.Minute, again)
	h.update(botsConfig("1", "max: 5"))
	h.clock = h.clock.Add(again)
	_, out = h.processed()
	require.Len(t, out, 1)
	assert.Equal(t, map[string]interface{}{"c": map[string]interface{}{"max": 5.0}}, decodeCustomConfigMap(t, out[0]).Data)
}

func TestCustomConfigMapCollector_ReportsGoneWithoutContent(t *testing.T) {
	for name, tc := range map[string]struct {
		rule   string
		change func(h *customConfigMapHarness)
	}{
		"deleted": {patternRule, func(h *customConfigMapHarness) {
			require.NoError(h.t, h.client.CoreV1().ConfigMaps("bots").Delete(h.t.Context(), "a-config", metav1.DeleteOptions{}))
		}},
		"label removed": {`[{namespaces: [bots], matchLabels: {app: bots}}]`, func(h *customConfigMapHarness) {
			cm := botsConfig("1", "max: 3")
			cm.Labels = nil
			h.update(cm)
		}},
		"now holds a cluster token": {patternRule, func(h *customConfigMapHarness) {
			cm := botsConfig("1", "max: 3")
			cm.Data["CLUSTER_TOKEN"] = leak
			h.update(cm)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCustomConfigMapHarness(t, tc.rule, botsConfig("1", "max: 3"))
			_, out := h.processed()
			require.Len(t, out, 1)

			tc.change(h)
			again, out := h.processed()
			require.Len(t, out, 1)
			assert.Equal(t, EventTypeDelete, out[0].EventType)
			assert.JSONEq(t, `{"uid": "1", "namespace": "bots", "name": "a-config"}`, string(out[0].Object.(json.RawMessage)))
			assert.Zero(t, again)

			_, out = h.processed()
			assert.Empty(t, out, "reported gone once")
		})
	}
}

func TestCustomConfigMapCollector_RecreatedUnderTheSameName(t *testing.T) {
	h := newCustomConfigMapHarness(t, patternRule, botsConfig("1", "max: 3"))
	h.processed()
	h.update(botsConfig("2", "max: 3"))

	_, out := h.processed()
	require.Len(t, out, 2)
	assert.Equal(t, EventTypeDelete, out[0].EventType)
	assert.Equal(t, "1", decodeCustomConfigMap(t, out[0]).UID)
	assert.Equal(t, EventTypeAdd, out[1].EventType)
	assert.Equal(t, "2", decodeCustomConfigMap(t, out[1]).UID)
}

// A failed read says nothing about whether the ConfigMap still exists.
func TestCustomConfigMapCollector_FailedReadKeepsWhatWasSent(t *testing.T) {
	h := newCustomConfigMapHarness(t, patternRule, botsConfig("1", "max: 3"))
	h.processed()
	forbidden := apierrors.NewForbidden(corev1.Resource("configmaps"), "a-config", nil)
	h.client.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, forbidden
	})

	_, err := h.process(types.NamespacedName{Namespace: "bots", Name: "a-config"})
	require.ErrorIs(t, err, forbidden)
	assert.Empty(t, h.batchChan)
	assert.Len(t, h.sent, 1)
}

func partialConfigMap(name string) *metav1.PartialObjectMetadata {
	return &metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "bots", Name: name},
	}
}

// End to end through the informers: only a selected ConfigMap is fetched and
// sent, a watch that is refused does not stop another, and Stop closes the
// output.
func TestCustomConfigMapCollector_Run(t *testing.T) {
	scheme := metadatafake.NewTestScheme()
	require.NoError(t, metav1.AddMetaToScheme(scheme))
	metadataClient := metadatafake.NewSimpleMetadataClient(scheme, partialConfigMap("a-config"), partialConfigMap("unrelated"))
	metadataClient.PrependReactor("list", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() == "locked" {
			return true, nil, apierrors.NewForbidden(corev1.Resource("configmaps"), "", nil)
		}
		return false, nil, nil
	})
	client := fake.NewClientset(botsConfig("1", "max: 3"))
	c := NewCustomConfigMapCollector(client, metadataClient,
		mustRules(t, `[{namespaces: [locked, bots], namePattern: "*-config"}]`),
		10, 10*time.Millisecond, logr.Discard(), nil)
	require.NoError(t, c.Start(t.Context()))

	select {
	case batch := <-c.GetResourceChannel():
		require.Len(t, batch, 1)
		assert.Equal(t, "bots/a-config", batch[0].Key)
	case <-time.After(10 * time.Second):
		t.Fatal("nothing collected")
	}
	for _, action := range client.Actions() {
		get, ok := action.(k8stesting.GetAction)
		require.True(t, ok, "only named reads of content, got %s", action.GetVerb())
		assert.Equal(t, "a-config", get.GetName())
	}

	require.NoError(t, c.Stop())
	require.NoError(t, c.Stop(), "Stop is safe to repeat")
	_, open := <-c.GetResourceChannel()
	assert.False(t, open)
	require.Error(t, c.Start(t.Context()), "a stopped collector cannot restart")
}
