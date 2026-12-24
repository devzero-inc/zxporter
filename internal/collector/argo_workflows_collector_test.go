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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

func cronWorkflowFixture(namespace string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "CronWorkflow",
		"metadata": map[string]interface{}{"name": "etl", "namespace": namespace, "uid": "cron-uid"},
		"spec": map[string]interface{}{
			"schedules":    []interface{}{"0 2 * * *"},
			"workflowSpec": map[string]interface{}{"entrypoint": "main"},
		},
		"status": map[string]interface{}{"phase": "Active"},
	}}
}

// workflowFixture is one run, started by the CronWorkflow cron unless it is "".
func workflowFixture(name, cron, phase string) *unstructured.Unstructured {
	meta := map[string]interface{}{"name": name, "namespace": "data", "uid": name + "-uid"}
	if cron != "" {
		meta["ownerReferences"] = []interface{}{map[string]interface{}{
			"apiVersion": "argoproj.io/v1alpha1", "kind": "CronWorkflow", "name": cron, "uid": "cron-uid", "controller": true,
		}}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Workflow", "metadata": meta,
		"spec": map[string]interface{}{"entrypoint": "main", "templates": []interface{}{map[string]interface{}{"name": "main"}}},
		"status": map[string]interface{}{
			"phase": phase, "startedAt": "2026-12-20T02:00:00Z",
			"nodes": map[string]interface{}{name: map[string]interface{}{"phase": phase}},
		},
	}}
}

func newArgoWorkflowsTestClient(absent bool, objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		argoWorkflowsGVRs[CronWorkflow]: "CronWorkflowList", argoWorkflowsGVRs[ArgoWorkflow]: "WorkflowList",
	}, objects...)
	if absent {
		client.PrependReactor("list", "*", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: argoWorkflowsGroup}, "")
		})
	}
	return client
}

func nextArgoEvent(t *testing.T, c *ArgoWorkflowsCollector) CollectedResource {
	t.Helper()
	select {
	case batch := <-c.GetResourceChannel():
		require.Len(t, batch, 1)
		return batch[0]
	case <-time.After(10 * time.Second):
		t.Fatal("no event reached the resource channel")
		return CollectedResource{}
	}
}

func TestCronWorkflowCollector_DeliversTheWholeObject(t *testing.T) {
	c := NewCronWorkflowCollector(newArgoWorkflowsTestClient(false, cronWorkflowFixture("data")),
		nil, nil, 1, time.Second, logr.Discard(), nil)
	require.NoError(t, c.Start(t.Context()))
	defer c.Stop() //nolint:errcheck

	got := nextArgoEvent(t, c)
	assert.Equal(t, CronWorkflow, got.ResourceType)
	assert.Equal(t, "data/etl", got.Key)
	assert.Equal(t, cronWorkflowFixture("data").Object, got.Object)
}

// A run is sent without its templates and node tree, and not again until its
// phase changes: the controller writes a running Workflow on every step.
func TestArgoWorkflowCollector_SendsASlimRunOncePerPhase(t *testing.T) {
	client := newArgoWorkflowsTestClient(false, workflowFixture("etl-1", "etl", "Running"))
	c := NewArgoWorkflowCollector(client, nil, nil, 1, time.Second, logr.Discard(), nil)
	require.NoError(t, c.Start(t.Context()))
	defer c.Stop() //nolint:errcheck

	added := nextArgoEvent(t, c)
	object := added.Object.(map[string]interface{})
	assert.Equal(t, ArgoWorkflow, added.ResourceType)
	assert.Equal(t, map[string]interface{}{"entrypoint": "main"}, object["spec"])
	assert.Equal(t, map[string]interface{}{"phase": "Running", "startedAt": "2026-12-20T02:00:00Z"}, object["status"])
	assert.Equal(t, "etl", metav1.GetControllerOf(&unstructured.Unstructured{Object: object}).Name)

	runs := client.Resource(argoWorkflowsGVRs[ArgoWorkflow]).Namespace("data")
	progress := workflowFixture("etl-1", "etl", "Running")
	require.NoError(t, unstructured.SetNestedField(progress.Object, "1/2", "status", "progress"))
	_, err := runs.Update(context.Background(), progress, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = runs.Update(context.Background(), workflowFixture("etl-1", "etl", "Succeeded"), metav1.UpdateOptions{})
	require.NoError(t, err)

	updated := nextArgoEvent(t, c)
	assert.Equal(t, EventTypeUpdate, updated.EventType)
	phase, _, _ := unstructured.NestedString(updated.Object.(map[string]interface{}), "status", "phase")
	assert.Equal(t, "Succeeded", phase, "the step's progress alone is not sent")
}

func TestArgoWorkflowsCollectors_FilterByExclusionAndNamespace(t *testing.T) {
	excluded := []ExcludedCronWorkflow{{Namespace: "data", Name: "etl"}}
	for _, tt := range []struct {
		name       string
		kind       ResourceType
		namespaces []string
		object     *unstructured.Unstructured
		sent       bool
	}{
		{"an excluded CronWorkflow", CronWorkflow, nil, cronWorkflowFixture("data"), false},
		{"its name in another namespace", CronWorkflow, nil, cronWorkflowFixture("prod"), true},
		{"a run of an excluded CronWorkflow", ArgoWorkflow, nil, workflowFixture("etl-1", "etl", "Running"), false},
		{"a standalone run named like it", ArgoWorkflow, nil, workflowFixture("etl", "", "Running"), true},
		{"outside the target namespaces", ArgoWorkflow, []string{"prod"}, workflowFixture("other-1", "other", "Running"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newArgoWorkflowsCollector(tt.kind, nil, tt.namespaces, excluded, 10, time.Second, logr.Discard(), nil)
			require.NoError(t, c.AddResource(tt.object))
			assert.Equal(t, tt.sent, len(c.batchChan) == 1)
		})
	}
}

func TestArgoWorkflowsCollector_IsAvailableFollowsTheServedCRD(t *testing.T) {
	for _, absent := range []bool{false, true} {
		c := NewArgoWorkflowCollector(newArgoWorkflowsTestClient(absent), nil, nil, 10, time.Second, logr.Discard(), nil)
		assert.Equal(t, !absent, c.IsAvailable(t.Context()))
	}
}

// Run with -race: a sender parked on a full batchChan must fall out through
// stopCh, and no sender may hit the closed channel.
func TestArgoWorkflowsCollector_StopIsSafeAgainstInFlightEvents(t *testing.T) {
	c := NewArgoWorkflowCollector(nil, nil, nil, 10, time.Second, logr.Discard(), nil)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				_ = c.AddResource(workflowFixture("etl-1", "etl", "Running"))
			}
		}()
	}
	assert.NoError(t, c.Stop())
	assert.NoError(t, c.Stop())
	wg.Wait()
}
