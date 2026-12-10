package collector

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func policyFixture(name, uid string, generation int64, targetKind string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "dakr.devzero.io/v1alpha1",
		"kind":       "WorkloadOptimizationPolicy",
		"metadata": map[string]interface{}{
			"name":       name,
			"uid":        uid,
			"generation": generation,
		},
		"spec": map[string]interface{}{"targetKind": targetKind},
	}}
}

func newPolicyTestCollector(period time.Duration, objects ...runtime.Object) (*WorkloadOptimizationPolicyCollector, *dynamicfake.FakeDynamicClient) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{workloadOptimizationPolicyGVR: "WorkloadOptimizationPolicyList"}, objects...)
	c := NewWorkloadOptimizationPolicyCollector(client, 100, 10*time.Millisecond, logr.Discard(), nil)
	c.manifestPeriod = period
	return c, client
}

// nextOfType returns the next collected item of the given type, skipping the
// other type, or fails when none arrives.
func nextOfType(t *testing.T, c *WorkloadOptimizationPolicyCollector, want ResourceType) CollectedResource {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case batch, ok := <-c.GetResourceChannel():
			require.True(t, ok, "resource channel closed before a %v item arrived", want)
			for _, item := range batch {
				if item.ResourceType == want {
					return item
				}
			}
		case <-timeout:
			t.Fatalf("no %v item arrived", want)
		}
	}
}

func startPolicyCollector(t *testing.T, c *WorkloadOptimizationPolicyCollector) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, c.Start(ctx))
	t.Cleanup(func() {
		cancel()
		_ = c.Stop()
	})
}

func manifestItems(t *testing.T, item CollectedResource) (string, []interface{}) {
	t.Helper()
	obj, ok := item.Object.(map[string]interface{})
	require.True(t, ok, "manifest object is %T", item.Object)
	observedAt, ok := obj["observedAt"].(string)
	require.True(t, ok, "manifest has no observedAt")
	items, ok := obj["items"].([]interface{})
	require.True(t, ok, "items must be a non-nil array, got %T", obj["items"])
	return observedAt, items
}

func TestWorkloadOptimizationPolicyCollector_SendsManifestEvenWhenEmpty(t *testing.T) {
	c, _ := newPolicyTestCollector(time.Hour)
	startPolicyCollector(t, c)

	observedAt, items := manifestItems(t, nextOfType(t, c, WorkloadOptimizationPolicyManifest))

	require.NotNil(t, items)
	require.Empty(t, items)
	parsed, err := time.Parse(time.RFC3339Nano, observedAt)
	require.NoError(t, err)
	require.Equal(t, time.UTC, parsed.Location())
	require.WithinDuration(t, time.Now(), parsed, time.Minute)
}

func TestWorkloadOptimizationPolicyCollector_ManifestListsEveryCachedPolicy(t *testing.T) {
	c, _ := newPolicyTestCollector(time.Hour,
		policyFixture("alpha", "uid-a", 3, "Deployment"),
		policyFixture("beta", "uid-b", 7, "StatefulSet"))
	startPolicyCollector(t, c)

	_, items := manifestItems(t, nextOfType(t, c, WorkloadOptimizationPolicyManifest))

	require.ElementsMatch(t, []interface{}{
		map[string]interface{}{"name": "alpha", "uid": "uid-a", "generation": int64(3)},
		map[string]interface{}{"name": "beta", "uid": "uid-b", "generation": int64(7)},
	}, items)
}

func TestWorkloadOptimizationPolicyCollector_ManifestRepeatsOnThePeriod(t *testing.T) {
	c, _ := newPolicyTestCollector(20 * time.Millisecond)
	startPolicyCollector(t, c)

	first, _ := manifestItems(t, nextOfType(t, c, WorkloadOptimizationPolicyManifest))
	second, _ := manifestItems(t, nextOfType(t, c, WorkloadOptimizationPolicyManifest))

	a, err := time.Parse(time.RFC3339Nano, first)
	require.NoError(t, err)
	b, err := time.Parse(time.RFC3339Nano, second)
	require.NoError(t, err)
	require.True(t, b.After(a), "second manifest observedAt %v is not after the first %v", b, a)
}

func TestWorkloadOptimizationPolicyCollector_UnchangedResyncSendsNothing(t *testing.T) {
	c, client := newPolicyTestCollector(time.Hour, policyFixture("alpha", "uid-a", 1, "Deployment"))
	startPolicyCollector(t, c)
	added := nextOfType(t, c, WorkloadOptimizationPolicy)
	require.Equal(t, EventTypeAdd, added.EventType)

	// A status-only write must stay silent; the following spec edit must be the
	// next policy item sent.
	statusOnly := policyFixture("alpha", "uid-a", 1, "Deployment")
	statusOnly.SetResourceVersion("2")
	require.NoError(t, unstructured.SetNestedField(statusOnly.Object, "synced", "status", "phase"))
	_, err := client.Resource(workloadOptimizationPolicyGVR).Update(context.Background(), statusOnly, metav1.UpdateOptions{})
	require.NoError(t, err)

	edited := policyFixture("alpha", "uid-a", 2, "StatefulSet")
	edited.SetResourceVersion("3")
	_, err = client.Resource(workloadOptimizationPolicyGVR).Update(context.Background(), edited, metav1.UpdateOptions{})
	require.NoError(t, err)

	next := nextOfType(t, c, WorkloadOptimizationPolicy)
	require.Equal(t, EventTypeUpdate, next.EventType)
	spec, _, _ := unstructured.NestedMap(next.Object.(*unstructured.Unstructured).Object, "spec")
	require.Equal(t, "StatefulSet", spec["targetKind"])
}

func TestWorkloadOptimizationPolicyCollector_DeleteSendsDeleteEvent(t *testing.T) {
	c, client := newPolicyTestCollector(time.Hour, policyFixture("alpha", "uid-a", 1, "Deployment"))
	startPolicyCollector(t, c)
	require.Equal(t, EventTypeAdd, nextOfType(t, c, WorkloadOptimizationPolicy).EventType)

	require.NoError(t, client.Resource(workloadOptimizationPolicyGVR).Delete(context.Background(), "alpha", metav1.DeleteOptions{}))

	deleted := nextOfType(t, c, WorkloadOptimizationPolicy)
	require.Equal(t, EventTypeDelete, deleted.EventType)
	require.Equal(t, "alpha", deleted.Object.(*unstructured.Unstructured).GetName())
	require.Equal(t, "alpha", deleted.Key)
}

// A lost ADD or UPDATE must not leave the control plane without the CR until
// someone edits it: every manifest tick re-sends each cached CR as an UPDATE,
// ahead of the manifest taken from the same cache read.
func TestWorkloadOptimizationPolicyCollector_ResendsEveryCachedPolicyBeforeEachPeriodicManifest(t *testing.T) {
	c, _ := newPolicyTestCollector(30*time.Millisecond,
		policyFixture("alpha", "uid-a", 3, "Deployment"),
		policyFixture("beta", "uid-b", 7, "StatefulSet"))
	startPolicyCollector(t, c)

	// Read items in order until the second periodic manifest: the first
	// manifest follows the startup ADDs, each later one follows a re-send.
	var sinceManifest []CollectedResource
	manifests := 0
	timeout := time.After(5 * time.Second)
	for manifests < 3 {
		select {
		case batch, ok := <-c.GetResourceChannel():
			require.True(t, ok)
			for _, item := range batch {
				if item.ResourceType != WorkloadOptimizationPolicyManifest {
					sinceManifest = append(sinceManifest, item)
					continue
				}
				manifests++
				if manifests >= 2 {
					resent := map[string]int64{}
					for _, r := range sinceManifest {
						// A startup ADD may be delivered after the first manifest.
						if r.EventType == EventTypeAdd {
							continue
						}
						require.Equal(t, WorkloadOptimizationPolicy, r.ResourceType)
						require.Equal(t, EventTypeUpdate, r.EventType, "a re-send is an UPDATE")
						obj := r.Object.(*unstructured.Unstructured)
						require.Equal(t, obj.GetName(), r.Key)
						resent[obj.GetName()] = obj.GetGeneration()
					}
					require.Equal(t, map[string]int64{"alpha": 3, "beta": 7}, resent,
						"manifest %d must follow a re-send of every cached CR", manifests)
				}
				sinceManifest = nil
			}
		case <-timeout:
			t.Fatalf("saw %d manifests, want 3", manifests)
		}
	}
}

// A start that cannot sync its cache stops the collector, so the informer
// factory, which runs on stopCh rather than ctx, does not keep listing and
// watching for a collector the manager never stops.
func TestWorkloadOptimizationPolicyCollector_FailedStartStopsTheInformers(t *testing.T) {
	c, _ := newPolicyTestCollector(time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.Error(t, c.Start(ctx))

	select {
	case <-c.stopCh:
	default:
		t.Fatal("the informer factory's stop channel is still open after a failed start")
	}
}

// Stop returns while a send is blocked on a full batch channel that nothing
// drains: the send gives up on stopCh instead of holding the read lock Stop
// needs.
func TestWorkloadOptimizationPolicyCollector_StopReturnsWhileASendIsBlocked(t *testing.T) {
	c, _ := newPolicyTestCollector(time.Hour)
	for i := 0; i < cap(c.batchChan); i++ {
		c.batchChan <- CollectedResource{}
	}
	sent := make(chan struct{})
	go func() {
		c.handlePolicyEvent(policyFixture("blocked", "uid-b", 1, "Deployment"), EventTypeAdd)
		close(sent)
	}()
	// Let the send reach the full channel.
	time.Sleep(50 * time.Millisecond)

	stopped := make(chan struct{})
	go func() {
		_ = c.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return while a send was blocked")
	}
	<-sent
}
