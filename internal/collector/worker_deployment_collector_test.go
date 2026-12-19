package collector

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

func workerDeploymentFixture(namespace, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "workers.cursor.com/v1",
		"kind":       "WorkerDeployment",
		"metadata": map[string]interface{}{
			"name":            name,
			"namespace":       namespace,
			"uid":             "wd-uid-1",
			"resourceVersion": "912",
		},
		"spec": map[string]interface{}{
			"readyReplicas": int64(3),
			"auth": map[string]interface{}{
				"apiKeySecretRef": map[string]interface{}{"name": "cursor-api-key", "key": "token"},
			},
			"template": map[string]interface{}{
				"spec": map[string]interface{}{
					"containers": []interface{}{
						map[string]interface{}{"name": "worker", "image": "cursor/worker:1"},
					},
				},
			},
		},
		"status": map[string]interface{}{"readyReplicas": int64(2)},
	}}
}

func newWorkerDeploymentTestClient(absent bool, objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{workerDeploymentGVR: "WorkerDeploymentList"}, objects...)
	if absent {
		client.PrependReactor("list", workerDeploymentGVR.Resource, func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewNotFound(workerDeploymentGVR.GroupResource(), "")
		})
	}
	return client
}

// The informer's initial list reaches the resource channel as the raw object,
// minus spec.auth: it names the pool's API-key secret, which DevZero must not store.
func TestWorkerDeploymentCollector_StartDeliversObjectWithoutSpecAuth(t *testing.T) {
	existing := workerDeploymentFixture("cursor", "agents")
	c := NewWorkerDeploymentCollector(newWorkerDeploymentTestClient(false, existing),
		nil, nil, 10, time.Second, logr.Discard(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, c.Start(ctx))
	defer c.Stop() //nolint:errcheck

	select {
	case batch := <-c.GetResourceChannel():
		require.Len(t, batch, 1)
		res := batch[0]
		assert.Equal(t, WorkerDeployment, res.ResourceType)
		assert.Equal(t, EventTypeAdd, res.EventType)
		assert.Equal(t, "cursor/agents", res.Key)

		payload, ok := res.Object.(map[string]interface{})
		require.True(t, ok, "payload should be the raw object map, got %T", res.Object)

		want := workerDeploymentFixture("cursor", "agents").Object
		unstructured.RemoveNestedField(want, "spec", "auth")
		assert.Equal(t, want, payload)
	case <-time.After(10 * time.Second):
		t.Fatal("expected the informer's initial list to reach the resource channel")
	}
}

// The strip works on a copy; mutating the informer's cached object would
// corrupt the shared cache.
func TestWorkerDeploymentCollector_HandleEventLeavesSourceObjectIntact(t *testing.T) {
	obj := workerDeploymentFixture("cursor", "agents")
	c := NewWorkerDeploymentCollector(nil, nil, nil, 10, time.Second, logr.Discard(), nil)

	c.handleWorkerDeploymentEvent(obj, EventTypeUpdate)

	res := <-c.batchChan
	_, found, _ := unstructured.NestedMap(res.Object.(map[string]interface{}), "spec", "auth")
	assert.False(t, found, "spec.auth must not be sent")
	_, found, _ = unstructured.NestedMap(obj.Object, "spec", "auth")
	assert.True(t, found, "the source object must keep spec.auth")
}

func TestWorkerDeploymentCollector_IsAvailableFollowsTheServedCRD(t *testing.T) {
	tests := []struct {
		name   string
		absent bool
		want   bool
	}{
		{name: "crd served", absent: false, want: true},
		{name: "crd absent", absent: true, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewWorkerDeploymentCollector(newWorkerDeploymentTestClient(tt.absent),
				nil, nil, 10, time.Second, logr.Discard(), nil)
			assert.Equal(t, tt.want, c.IsAvailable(context.Background()))
		})
	}
}

func TestWorkerDeploymentCollector_FiltersByExclusionAndNamespace(t *testing.T) {
	tests := []struct {
		name       string
		namespaces []string
		excluded   []ExcludedWorkerDeployment
		objNS      string
		objName    string
		wantSent   bool
	}{
		{name: "excluded object dropped", excluded: []ExcludedWorkerDeployment{{Namespace: "cursor", Name: "agents"}}, objNS: "cursor", objName: "agents"},
		{name: "same name in another namespace kept", excluded: []ExcludedWorkerDeployment{{Namespace: "cursor", Name: "agents"}}, objNS: "prod", objName: "agents", wantSent: true},
		{name: "outside target namespaces dropped", namespaces: []string{"cursor"}, objNS: "other", objName: "agents"},
		{name: "inside target namespaces kept", namespaces: []string{"cursor"}, objNS: "cursor", objName: "agents", wantSent: true},
		{name: "empty namespace entry is cluster-wide", namespaces: []string{""}, objNS: "anything", objName: "agents", wantSent: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewWorkerDeploymentCollector(nil, tt.namespaces, tt.excluded, 10, time.Second, logr.Discard(), nil)
			c.handleWorkerDeploymentEvent(workerDeploymentFixture(tt.objNS, tt.objName), EventTypeAdd)
			if tt.wantSent {
				assert.Len(t, c.batchChan, 1)
			} else {
				assert.Empty(t, c.batchChan)
			}
		})
	}
}

func TestWorkerDeploymentCollector_StopIsIdempotentAndDropsLaterEvents(t *testing.T) {
	c := NewWorkerDeploymentCollector(nil, nil, nil, 10, time.Second, logr.Discard(), nil)

	require.NoError(t, c.Stop())
	require.NoError(t, c.Stop())

	assert.NotPanics(t, func() {
		c.handleWorkerDeploymentEvent(workerDeploymentFixture("cursor", "agents"), EventTypeAdd)
	})
}

// Run with -race: a sender parked on a full batchChan must fall out through
// stopCh, and no sender may hit the closed channel.
func TestWorkerDeploymentCollector_StopIsSafeAgainstInFlightEvents(t *testing.T) {
	c := NewWorkerDeploymentCollector(nil, nil, nil, 10, time.Second, logr.Discard(), nil)
	obj := workerDeploymentFixture("cursor", "agents")

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 50; j++ {
				c.handleWorkerDeploymentEvent(obj, EventTypeUpdate)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		assert.NoError(t, c.Stop())
	}()
	close(start)
	wg.Wait()
}
