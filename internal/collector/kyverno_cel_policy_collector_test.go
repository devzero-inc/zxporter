package collector

import (
	"context"
	"errors"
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
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// celAPIResources builds a discovery resource list for one policies.kyverno.io
// version. Each entry is kind -> namespaced.
func celAPIResources(version string, kinds map[string]bool, resourceNames map[string]string) *metav1.APIResourceList {
	list := &metav1.APIResourceList{GroupVersion: kyvernoCELPolicyGroup + "/" + version}
	for kind, namespaced := range kinds {
		list.APIResources = append(list.APIResources,
			metav1.APIResource{Name: resourceNames[kind], Kind: kind, Namespaced: namespaced},
			metav1.APIResource{Name: resourceNames[kind] + "/status", Kind: kind, Namespaced: namespaced},
		)
	}
	return list
}

var celResourceNames = map[string]string{
	"ValidatingPolicy":           "validatingpolicies",
	"NamespacedValidatingPolicy": "namespacedvalidatingpolicies",
	"MutatingPolicy":             "mutatingpolicies",
	"DeletingPolicy":             "deletingpolicies",
	"NamespacedDeletingPolicy":   "namespaceddeletingpolicies",
	"PolicyException":            "policyexceptions",
}

func TestDiscoverKyvernoCELPolicies(t *testing.T) {
	cases := []struct {
		name      string
		resources []*metav1.APIResourceList
		want      []kyvernoCELPolicyResource
	}{
		{
			name: "group not installed yields nothing",
			resources: []*metav1.APIResourceList{
				{GroupVersion: "kyverno.io/v1", APIResources: []metav1.APIResource{{Name: "clusterpolicies", Kind: "ClusterPolicy"}}},
			},
			want: []kyvernoCELPolicyResource{},
		},
		{
			// FakeDiscovery reports the first listed version as preferred.
			name: "preferred version wins over an older version serving the same kind",
			resources: []*metav1.APIResourceList{
				celAPIResources("v1beta1", map[string]bool{"ValidatingPolicy": false}, celResourceNames),
				celAPIResources("v1alpha1", map[string]bool{"ValidatingPolicy": false}, celResourceNames),
			},
			want: []kyvernoCELPolicyResource{
				{Kind: "ValidatingPolicy", GVR: schema.GroupVersionResource{Group: kyvernoCELPolicyGroup, Version: "v1beta1", Resource: "validatingpolicies"}},
			},
		},
		{
			name: "a kind the preferred version lacks falls back to the next version",
			resources: []*metav1.APIResourceList{
				celAPIResources("v1", map[string]bool{"DeletingPolicy": false}, celResourceNames),
				celAPIResources("v1beta1", map[string]bool{"DeletingPolicy": false, "NamespacedDeletingPolicy": true}, celResourceNames),
			},
			want: []kyvernoCELPolicyResource{
				{Kind: "DeletingPolicy", GVR: schema.GroupVersionResource{Group: kyvernoCELPolicyGroup, Version: "v1", Resource: "deletingpolicies"}},
				{Kind: "NamespacedDeletingPolicy", GVR: schema.GroupVersionResource{Group: kyvernoCELPolicyGroup, Version: "v1beta1", Resource: "namespaceddeletingpolicies"}, Namespaced: true},
			},
		},
		{
			name: "PolicyException and subresources are not watched; scope is carried",
			resources: []*metav1.APIResourceList{
				celAPIResources("v1", map[string]bool{
					"PolicyException":            true,
					"MutatingPolicy":             false,
					"NamespacedValidatingPolicy": true,
				}, celResourceNames),
			},
			want: []kyvernoCELPolicyResource{
				{Kind: "MutatingPolicy", GVR: schema.GroupVersionResource{Group: kyvernoCELPolicyGroup, Version: "v1", Resource: "mutatingpolicies"}},
				{Kind: "NamespacedValidatingPolicy", GVR: schema.GroupVersionResource{Group: kyvernoCELPolicyGroup, Version: "v1", Resource: "namespacedvalidatingpolicies"}, Namespaced: true},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dc := &discoveryfake.FakeDiscovery{Fake: &clienttesting.Fake{Resources: tc.resources}}
			got, err := discoverKyvernoCELPolicies(dc)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDiscoverKyvernoCELPolicies_ReturnsTheGroupListingError(t *testing.T) {
	listErr := errors.New("discovery unavailable")
	fake := &clienttesting.Fake{}
	fake.AddReactor("get", "group", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, listErr
	})
	dc := &discoveryfake.FakeDiscovery{Fake: fake}

	got, err := discoverKyvernoCELPolicies(dc)

	require.ErrorIs(t, err, listErr)
	assert.Empty(t, got)
}

func celPolicyFixture(apiVersion, kind, namespace string, spec map[string]interface{}) *unstructured.Unstructured {
	meta := map[string]interface{}{"name": "p", "uid": "uid-1"}
	if namespace != "" {
		meta["namespace"] = namespace
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata":   meta,
		"spec":       spec,
	}}
}

func TestKyvernoPolicyCollector_ProcessPolicy_CELKinds(t *testing.T) {
	twoEntries := []interface{}{
		map[string]interface{}{"expression": "true"},
		map[string]interface{}{"expression": "false"},
	}
	cases := []struct {
		name           string
		obj            *unstructured.Unstructured
		wantActions    string
		wantBackground bool
		wantRuleCount  int
	}{
		{
			name: "ValidatingPolicy counts validations and joins validationActions",
			obj: celPolicyFixture("policies.kyverno.io/v1", "ValidatingPolicy", "", map[string]interface{}{
				"validationActions": []interface{}{"Deny", "Audit"},
				"validations":       twoEntries,
				"evaluation":        map[string]interface{}{"background": map[string]interface{}{"enabled": false}},
			}),
			wantActions:    "Deny, Audit",
			wantBackground: false,
			wantRuleCount:  2,
		},
		{
			name: "NamespacedValidatingPolicy defaults background to true",
			obj: celPolicyFixture("policies.kyverno.io/v1beta1", "NamespacedValidatingPolicy", "team-a", map[string]interface{}{
				"validationActions": []interface{}{"Audit"},
				"validations":       twoEntries[:1],
			}),
			wantActions:    "Audit",
			wantBackground: true,
			wantRuleCount:  1,
		},
		{
			name: "ImageValidatingPolicy counts validations",
			obj: celPolicyFixture("policies.kyverno.io/v1", "ImageValidatingPolicy", "", map[string]interface{}{
				"validationActions": []interface{}{"Warn"},
				"validations":       twoEntries,
			}),
			wantActions:    "Warn",
			wantBackground: true,
			wantRuleCount:  2,
		},
		{
			name: "MutatingPolicy counts mutations and carries no action",
			obj: celPolicyFixture("policies.kyverno.io/v1", "MutatingPolicy", "", map[string]interface{}{
				"mutations":  twoEntries,
				"evaluation": map[string]interface{}{"background": map[string]interface{}{"enabled": false}},
			}),
			wantBackground: false,
			wantRuleCount:  2,
		},
		{
			name: "GeneratingPolicy defaults generateExisting to false",
			obj: celPolicyFixture("policies.kyverno.io/v1", "GeneratingPolicy", "", map[string]interface{}{
				"generate": twoEntries[:1],
			}),
			wantBackground: false,
			wantRuleCount:  1,
		},
		{
			name: "NamespacedGeneratingPolicy reads generateExisting",
			obj: celPolicyFixture("policies.kyverno.io/v1", "NamespacedGeneratingPolicy", "team-a", map[string]interface{}{
				"generate":   twoEntries,
				"evaluation": map[string]interface{}{"generateExisting": map[string]interface{}{"enabled": true}},
			}),
			wantBackground: true,
			wantRuleCount:  2,
		},
		{
			name: "DeletingPolicy counts conditions and always runs in the background",
			obj: celPolicyFixture("policies.kyverno.io/v1alpha1", "DeletingPolicy", "", map[string]interface{}{
				"schedule":   "*/5 * * * *",
				"conditions": twoEntries,
			}),
			wantBackground: true,
			wantRuleCount:  2,
		},
	}

	c, _ := newTestKyvernoPolicyCollector()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			processed := c.processPolicy(tc.obj)

			assert.Equal(t, tc.obj.GetKind(), processed["kind"])
			assert.Equal(t, tc.obj.GetAPIVersion(), processed["apiVersion"])
			assert.Equal(t, tc.obj.GetNamespace(), processed["namespace"])
			assert.Equal(t, tc.wantActions, processed["validationFailureAction"])
			assert.Equal(t, tc.wantBackground, processed["background"])
			assert.Equal(t, tc.wantRuleCount, processed["ruleCount"])
			assert.Equal(t, []string{}, processed["ruleNames"])
		})
	}
}

// TestKyvernoPolicyCollector_Start_WatchesCELKindsAtTheirScope drives Start
// against fake clients: a cluster-scoped CEL policy is emitted whatever the
// target namespace, a namespaced one only from the target namespace, and a
// re-discovery adds the kinds a Kyverno upgrade introduces.
func TestKyvernoPolicyCollector_Start_WatchesCELKindsAtTheirScope(t *testing.T) {
	vpGVR := schema.GroupVersionResource{Group: kyvernoCELPolicyGroup, Version: "v1", Resource: "validatingpolicies"}
	nvpGVR := schema.GroupVersionResource{Group: kyvernoCELPolicyGroup, Version: "v1", Resource: "namespacedvalidatingpolicies"}
	dpGVR := schema.GroupVersionResource{Group: kyvernoCELPolicyGroup, Version: "v1", Resource: "deletingpolicies"}

	vp := celPolicyFixture("policies.kyverno.io/v1", "ValidatingPolicy", "", map[string]interface{}{})
	vp.SetName("cluster-vp")
	nvpIn := celPolicyFixture("policies.kyverno.io/v1", "NamespacedValidatingPolicy", "team-a", map[string]interface{}{})
	nvpIn.SetName("in-target")
	nvpOut := celPolicyFixture("policies.kyverno.io/v1", "NamespacedValidatingPolicy", "team-b", map[string]interface{}{})
	nvpOut.SetName("outside-target")
	dp := celPolicyFixture("policies.kyverno.io/v1", "DeletingPolicy", "", map[string]interface{}{})
	dp.SetName("later-dp")

	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			kyvernoPolicyGVR:        "PolicyList",
			kyvernoClusterPolicyGVR: "ClusterPolicyList",
			vpGVR:                   "ValidatingPolicyList",
			nvpGVR:                  "NamespacedValidatingPolicyList",
			dpGVR:                   "DeletingPolicyList",
		},
		vp, nvpIn, nvpOut, dp,
	)
	discoveryClient := &discoveryfake.FakeDiscovery{Fake: &clienttesting.Fake{}}
	discoveryClient.Resources = []*metav1.APIResourceList{
		celAPIResources("v1", map[string]bool{"ValidatingPolicy": false, "NamespacedValidatingPolicy": true}, map[string]string{
			"ValidatingPolicy":           "validatingpolicies",
			"NamespacedValidatingPolicy": "namespacedvalidatingpolicies",
		}),
	}

	c := NewKyvernoPolicyCollector(dynamicClient, discoveryClient, []string{"team-a"}, 10, 50*time.Millisecond, logr.Discard(), nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.True(t, c.IsAvailable(ctx))
	require.NoError(t, c.Start(ctx))

	collected := map[string]string{}
	drain := func(want int) {
		deadline := time.After(5 * time.Second)
		for len(collected) < want {
			select {
			case batch := <-c.GetResourceChannel():
				for _, r := range batch {
					collected[r.Key] = r.Object.(map[string]interface{})["kind"].(string)
				}
			case <-deadline:
				t.Fatalf("timed out with %v", collected)
			}
		}
	}
	drain(2)
	assert.Equal(t, map[string]string{
		"cluster-vp":       "ValidatingPolicy",
		"team-a/in-target": "NamespacedValidatingPolicy",
	}, collected)

	// A Kyverno upgrade adds DeletingPolicy; the next discovery tick watches it.
	discoveryClient.Resources[0].APIResources = append(discoveryClient.Resources[0].APIResources,
		metav1.APIResource{Name: "deletingpolicies", Kind: "DeletingPolicy"})
	resources, err := discoverKyvernoCELPolicies(discoveryClient)
	require.NoError(t, err)
	require.NoError(t, c.watchCELPolicies(ctx, resources))
	drain(3)
	assert.Equal(t, "DeletingPolicy", collected["later-dp"])
	_, leaked := collected["team-b/outside-target"]
	assert.False(t, leaked, "a namespaced CEL policy outside the target namespace must not be collected")

	require.NoError(t, c.Stop())
}

// TestKyvernoPolicyCollector_Start_KeepsKyvernoV1WhenACELKindCannotBeListed:
// a CEL kind whose list is refused (a ClusterRole without policies.kyverno.io)
// must not fail Start, which would stop the ClusterPolicy collection that
// worked before the CEL kinds were added.
func TestKyvernoPolicyCollector_Start_KeepsKyvernoV1WhenACELKindCannotBeListed(t *testing.T) {
	vpGVR := schema.GroupVersionResource{Group: kyvernoCELPolicyGroup, Version: "v1", Resource: "validatingpolicies"}
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			kyvernoPolicyGVR:        "PolicyList",
			kyvernoClusterPolicyGVR: "ClusterPolicyList",
			vpGVR:                   "ValidatingPolicyList",
		},
		clusterPolicyFixture(),
	)
	dynamicClient.PrependReactor("list", "validatingpolicies", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(vpGVR.GroupResource(), "", errors.New("no RBAC"))
	})
	discoveryClient := &discoveryfake.FakeDiscovery{Fake: &clienttesting.Fake{Resources: []*metav1.APIResourceList{
		celAPIResources("v1", map[string]bool{"ValidatingPolicy": false}, celResourceNames),
	}}}

	c := NewKyvernoPolicyCollector(dynamicClient, discoveryClient, nil, 10, 50*time.Millisecond, logr.Discard(), nil)
	c.syncTimeout = 200 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	require.NoError(t, c.Start(ctx))
	defer c.Stop() //nolint:errcheck

	select {
	case batch := <-c.GetResourceChannel():
		require.Len(t, batch, 1)
		assert.Equal(t, "ClusterPolicy", batch[0].Object.(map[string]interface{})["kind"])
	case <-time.After(5 * time.Second):
		t.Fatal("ClusterPolicy was not collected")
	}
}
