package nodemon

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"go.uber.org/zap"
)

var testGVRs = map[schema.GroupVersionResource]string{
	kindToGVR[KindPod]:          "PodList",
	kindToGVR[KindReplicaSet]:   "ReplicaSetList",
	kindToGVR[KindDeployment]:   "DeploymentList",
	kindToGVR[KindStatefulSet]:  "StatefulSetList",
	kindToGVR[KindDaemonSet]:    "DaemonSetList",
	kindToGVR[KindJob]:          "JobList",
	kindToGVR[KindCronJob]:      "CronJobList",
	kindToGVR[KindWorkflow]:     "WorkflowList",
	kindToGVR[KindCronWorkflow]: "CronWorkflowList",
	kindToGVR[KindRollout]:      "RolloutList",
}

func TestFindWorkloadForPod(t *testing.T) {
	ctx := context.Background()
	isController := true

	t.Run("pod with no owner returns empty", func(t *testing.T) {
		pod := newUnstructuredObj("v1", "Pod", "my-pod", "default", nil, nil)
		r := newTestResolver(t, nil, pod)

		kind, name, err := r.FindWorkloadForPod(ctx, "my-pod", "default")
		require.NoError(t, err)
		require.Equal(t, KindPod, kind)
		require.Equal(t, "my-pod", name)
	})

	t.Run("pod owned by replicaset owned by deployment", func(t *testing.T) {
		pod := newUnstructuredObj(
			"v1",
			"Pod",
			"my-deploy-abc-xyz",
			"default",
			nil,
			[]metav1.OwnerReference{
				{Kind: KindReplicaSet, Name: "my-deploy-abc", Controller: &isController},
			},
		)
		rs := newUnstructuredObj(
			"apps/v1",
			"ReplicaSet",
			"my-deploy-abc",
			"default",
			nil,
			[]metav1.OwnerReference{
				{Kind: KindDeployment, Name: "my-deploy", Controller: &isController},
			},
		)
		r := newTestResolver(t, nil, pod, rs)

		kind, name, err := r.FindWorkloadForPod(ctx, "my-deploy-abc-xyz", "default")
		require.NoError(t, err)
		require.Equal(t, KindDeployment, kind)
		require.Equal(t, "my-deploy", name)
	})

	t.Run("pod owned by replicaset with no deployment", func(t *testing.T) {
		pod := newUnstructuredObj(
			"v1",
			"Pod",
			"my-rs-xyz",
			"default",
			nil,
			[]metav1.OwnerReference{
				{Kind: KindReplicaSet, Name: "my-rs", Controller: &isController},
			},
		)
		rs := newUnstructuredObj("apps/v1", "ReplicaSet", "my-rs", "default", nil, nil)
		r := newTestResolver(t, nil, pod, rs)

		kind, name, err := r.FindWorkloadForPod(ctx, "my-rs-xyz", "default")
		require.NoError(t, err)
		require.Equal(t, KindReplicaSet, kind)
		require.Equal(t, "my-rs", name)
	})

	t.Run("pod owned by replicaset owned by rollout", func(t *testing.T) {
		pod := newUnstructuredObj(
			"v1",
			"Pod",
			"my-rollout-abc-xyz",
			"default",
			nil,
			[]metav1.OwnerReference{
				{Kind: KindReplicaSet, Name: "my-rollout-abc", Controller: &isController},
			},
		)
		rs := newUnstructuredObj(
			"apps/v1",
			"ReplicaSet",
			"my-rollout-abc",
			"default",
			nil,
			[]metav1.OwnerReference{
				{Kind: KindRollout, Name: "my-rollout", Controller: &isController},
			},
		)
		r := newTestResolver(t, nil, pod, rs)

		kind, name, err := r.FindWorkloadForPod(ctx, "my-rollout-abc-xyz", "default")
		require.NoError(t, err)
		require.Equal(t, KindRollout, kind)
		require.Equal(t, "my-rollout", name)
	})

	t.Run("pod owned by statefulset", func(t *testing.T) {
		pod := newUnstructuredObj(
			"v1",
			"Pod",
			"my-sts-0",
			"default",
			nil,
			[]metav1.OwnerReference{
				{Kind: KindStatefulSet, Name: "my-sts", Controller: &isController},
			},
		)
		r := newTestResolver(t, nil, pod)

		kind, name, err := r.FindWorkloadForPod(ctx, "my-sts-0", "default")
		require.NoError(t, err)
		require.Equal(t, KindStatefulSet, kind)
		require.Equal(t, "my-sts", name)
	})

	t.Run("pod owned by daemonset", func(t *testing.T) {
		pod := newUnstructuredObj(
			"v1",
			"Pod",
			"my-ds-abc",
			"default",
			nil,
			[]metav1.OwnerReference{
				{Kind: KindDaemonSet, Name: "my-ds", Controller: &isController},
			},
		)
		r := newTestResolver(t, nil, pod)

		kind, name, err := r.FindWorkloadForPod(ctx, "my-ds-abc", "default")
		require.NoError(t, err)
		require.Equal(t, KindDaemonSet, kind)
		require.Equal(t, "my-ds", name)
	})

	t.Run("pod owned by job owned by cronjob", func(t *testing.T) {
		pod := newUnstructuredObj(
			"v1",
			"Pod",
			"my-cron-job-abc-xyz",
			"default",
			nil,
			[]metav1.OwnerReference{
				{Kind: KindJob, Name: "my-cron-job-abc", Controller: &isController},
			},
		)
		job := newUnstructuredObj(
			"batch/v1",
			"Job",
			"my-cron-job-abc",
			"default",
			nil,
			[]metav1.OwnerReference{
				{Kind: KindCronJob, Name: "my-cron", Controller: &isController},
			},
		)
		r := newTestResolver(t, nil, pod, job)

		kind, name, err := r.FindWorkloadForPod(ctx, "my-cron-job-abc-xyz", "default")
		require.NoError(t, err)
		require.Equal(t, KindCronJob, kind)
		require.Equal(t, "my-cron", name)
	})

	for _, tt := range []struct {
		name     string
		runs     []*unstructured.Unstructured
		wantKind string
		wantName string
	}{
		{
			"pod of a workflow a cronworkflow started",
			[]*unstructured.Unstructured{newUnstructuredObj("argoproj.io/v1alpha1", "Workflow", "etl-1", "default", nil,
				[]metav1.OwnerReference{{Kind: KindCronWorkflow, Name: "etl", Controller: &isController}})},
			KindCronWorkflow, "etl",
		},
		{
			"pod of a standalone workflow",
			[]*unstructured.Unstructured{newUnstructuredObj("argoproj.io/v1alpha1", "Workflow", "etl-1", "default", nil, nil)},
			KindWorkflow, "etl-1",
		},
		{"pod of a workflow already deleted", nil, KindWorkflow, "etl-1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := newUnstructuredObj("v1", "Pod", "etl-1-load-1", "default", nil,
				[]metav1.OwnerReference{{Kind: KindWorkflow, Name: "etl-1", Controller: &isController}})
			r := newTestResolver(t, nil, append(tt.runs, pod)...)

			kind, name, err := r.FindWorkloadForPod(ctx, "etl-1-load-1", "default")
			require.NoError(t, err)
			require.Equal(t, tt.wantKind, kind)
			require.Equal(t, tt.wantName, name)
		})
	}

	t.Run("pod owned by job with no cronjob", func(t *testing.T) {
		pod := newUnstructuredObj("v1", "Pod", "my-job-xyz", "default", nil,
			[]metav1.OwnerReference{{Kind: KindJob, Name: "my-job", Controller: &isController}},
		)
		job := newUnstructuredObj("batch/v1", "Job", "my-job", "default", nil, nil)
		r := newTestResolver(t, nil, pod, job)

		kind, name, err := r.FindWorkloadForPod(ctx, "my-job-xyz", "default")
		require.NoError(t, err)
		require.Equal(t, KindJob, kind)
		require.Equal(t, "my-job", name)
	})

	t.Run("label-based resolution uses label name and owner kind", func(t *testing.T) {
		pod := newUnstructuredObj(
			"v1",
			"Pod",
			"my-deploy-abc-xyz",
			"default",
			map[string]string{"app.kubernetes.io/name": "my-app"},
			[]metav1.OwnerReference{
				{Kind: KindReplicaSet, Name: "my-deploy-abc", Controller: &isController},
			},
		)
		rs := newUnstructuredObj(
			"apps/v1",
			"ReplicaSet",
			"my-deploy-abc",
			"default",
			nil,
			[]metav1.OwnerReference{
				{Kind: KindDeployment, Name: "my-deploy", Controller: &isController},
			},
		)
		r := newTestResolver(t, []string{"app.kubernetes.io/name"}, pod, rs)

		kind, name, err := r.FindWorkloadForPod(ctx, "my-deploy-abc-xyz", "default")
		require.NoError(t, err)
		require.Equal(t, KindDeployment, kind)
		require.Equal(t, "my-app", name)
	})

	t.Run("label-based resolution with no owner returns pod kind", func(t *testing.T) {
		pod := newUnstructuredObj("v1", "Pod", "bare-pod", "default",
			map[string]string{"app": "my-app"},
			nil,
		)
		r := newTestResolver(t, []string{"app"}, pod)

		kind, name, err := r.FindWorkloadForPod(ctx, "bare-pod", "default")
		require.NoError(t, err)
		require.Equal(t, KindPod, kind)
		require.Equal(t, "my-app", name)
	})

	t.Run("second call returns cached result", func(t *testing.T) {
		pod := newUnstructuredObj("v1", "Pod", "cached-pod", "default", nil, nil)
		r := newTestResolver(t, nil, pod)

		kind1, name1, err := r.FindWorkloadForPod(ctx, "cached-pod", "default")
		require.NoError(t, err)

		kind2, name2, err := r.FindWorkloadForPod(ctx, "cached-pod", "default")
		require.NoError(t, err)
		require.Equal(t, kind1, kind2)
		require.Equal(t, name1, name2)
	})

	t.Run("pod not found returns error", func(t *testing.T) {
		r := newTestResolver(t, nil)

		_, _, err := r.FindWorkloadForPod(ctx, "missing-pod", "default")
		require.Error(t, err)
	})

	t.Run("replicaset fetch error falls back to pod", func(t *testing.T) {
		pod := newUnstructuredObj(
			"v1",
			"Pod",
			"orphan-pod",
			"default",
			nil,
			[]metav1.OwnerReference{
				{Kind: KindReplicaSet, Name: "deleted-rs", Controller: &isController},
			},
		)
		// ReplicaSet not in fake client — will cause fetch error
		r := newTestResolver(t, nil, pod)

		kind, name, err := r.FindWorkloadForPod(ctx, "orphan-pod", "default")
		require.NoError(t, err)
		require.Equal(t, KindPod, kind)
		require.Equal(t, "orphan-pod", name)
	})
}

func TestFindWorkloadForPod_FailedOwnerLookup(t *testing.T) {
	isController := true
	gr := schema.GroupResource{Resource: "owners"}
	unavailable := apierrors.NewTooManyRequests("busy", 1)
	forbidden := apierrors.NewForbidden(gr, "x", nil)
	owned := func(apiVersion, kind, name, ownerKind, owner string, labels map[string]string) *unstructured.Unstructured {
		return newUnstructuredObj(apiVersion, kind, name, "default", labels,
			[]metav1.OwnerReference{{Kind: ownerKind, Name: owner, Controller: &isController}})
	}

	for _, tt := range []struct {
		name               string
		ownerKind          string
		owner              *unstructured.Unstructured
		labelled           bool
		lookupErr          error
		wantKind, wantName string // during the failure; empty when it must be an error
		thenKind, thenName string // once lookups work again
	}{
		{"cronworkflow run, busy", KindWorkflow, owned("argoproj.io/v1alpha1", "Workflow", "run", KindCronWorkflow, "etl", nil), false, unavailable, "", "", KindCronWorkflow, "etl"},
		{"replicaset, busy", KindReplicaSet, owned("apps/v1", "ReplicaSet", "run", KindDeployment, "api", nil), false, unavailable, "", "", KindDeployment, "api"},
		{"job, busy", KindJob, owned("batch/v1", "Job", "run", KindCronJob, "nightly", nil), false, unavailable, "", "", KindCronJob, "nightly"},
		{"named by a label, busy", KindReplicaSet, owned("apps/v1", "ReplicaSet", "run", KindDeployment, "api", nil), true, unavailable, "", "", KindDeployment, "by-label"},
		{"cronworkflow run, forbidden", KindWorkflow, owned("argoproj.io/v1alpha1", "Workflow", "run", KindCronWorkflow, "etl", nil), false, forbidden, KindWorkflow, "run", KindWorkflow, "run"},
		{"replicaset, forbidden", KindReplicaSet, owned("apps/v1", "ReplicaSet", "run", KindDeployment, "api", nil), false, forbidden, KindPod, "pod", KindPod, "pod"},
		{"named by a label, forbidden", KindReplicaSet, owned("apps/v1", "ReplicaSet", "run", KindDeployment, "api", nil), true, forbidden, KindReplicaSet, "by-label", KindReplicaSet, "by-label"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var labels map[string]string
			if tt.labelled {
				labels = map[string]string{"app": "by-label"}
			}
			client := newTestClient(tt.owner, owned("v1", "Pod", "pod", tt.ownerKind, "run", labels))
			failing := true
			client.PrependReactor("get", kindToGVR[tt.ownerKind].Resource, func(clienttesting.Action) (bool, runtime.Object, error) {
				return failing, nil, tt.lookupErr
			})
			r := NewWorkloadResolver(client, WorkloadResolverConfig{LabelKeys: []string{"app"}}, logr.Discard())

			kind, name, err := r.FindWorkloadForPod(context.Background(), "pod", "default")
			if tt.wantKind == "" {
				require.ErrorIs(t, err, tt.lookupErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, []string{tt.wantKind, tt.wantName}, []string{kind, name})

			failing = false
			kind, name, err = r.FindWorkloadForPod(context.Background(), "pod", "default")
			require.NoError(t, err)
			require.Equal(t, []string{tt.thenKind, tt.thenName}, []string{kind, name})
		})
	}
}

func newTestResolver(
	t *testing.T,
	labelKeys []string,
	objects ...*unstructured.Unstructured,
) WorkloadResolver {
	t.Helper()

	zapLog, _ := zap.NewDevelopment()
	log := zapr.NewLogger(zapLog)

	return NewWorkloadResolver(newTestClient(objects...), WorkloadResolverConfig{
		LabelKeys: labelKeys,
		CacheSize: 128,
	}, log)
}

func newTestClient(objects ...*unstructured.Unstructured) *fakedynamic.FakeDynamicClient {
	runtimeObjects := make([]runtime.Object, 0, len(objects))
	for _, obj := range objects {
		runtimeObjects = append(runtimeObjects, obj)
	}

	return fakedynamic.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		testGVRs,
		runtimeObjects...)
}

//nolint:unparam // namespace is always "default" in tests, which is intentional
func newUnstructuredObj(
	apiVersion, kind, name, namespace string,
	labels map[string]string,
	ownerRefs []metav1.OwnerReference,
) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": apiVersion,
			"kind":       kind,
			"metadata": map[string]any{
				"name":      name,
				"namespace": namespace,
			},
		},
	}

	if labels != nil {
		obj.SetLabels(labels)
	}

	if len(ownerRefs) > 0 {
		obj.SetOwnerReferences(ownerRefs)
	}

	return obj
}
