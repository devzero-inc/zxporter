package nodemon

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	lru "github.com/hashicorp/golang-lru/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

const (
	KindPod         = "Pod"
	KindJob         = "Job"
	KindCronJob     = "CronJob"
	KindRollout     = "Rollout"
	KindDaemonSet   = "DaemonSet"
	KindDeployment  = "Deployment"
	KindStatefulSet = "StatefulSet"
	KindReplicaSet  = "ReplicaSet"

	KindWorkflow     = "Workflow"     // argoproj.io
	KindCronWorkflow = "CronWorkflow" // argoproj.io
)

var kindToGVR = map[string]schema.GroupVersionResource{
	KindPod:         {Group: "", Version: "v1", Resource: "pods"},
	KindReplicaSet:  {Group: "apps", Version: "v1", Resource: "replicasets"},
	KindDeployment:  {Group: "apps", Version: "v1", Resource: "deployments"},
	KindStatefulSet: {Group: "apps", Version: "v1", Resource: "statefulsets"},
	KindDaemonSet:   {Group: "apps", Version: "v1", Resource: "daemonsets"},
	KindJob:         {Group: "batch", Version: "v1", Resource: "jobs"},
	KindCronJob:     {Group: "batch", Version: "v1", Resource: "cronjobs"},
	KindRollout:     {Group: "argoproj.io", Version: "v1alpha1", Resource: "rollouts"},

	KindWorkflow:     {Group: "argoproj.io", Version: "v1alpha1", Resource: "workflows"},
	KindCronWorkflow: {Group: "argoproj.io", Version: "v1alpha1", Resource: "cronworkflows"},
}

// Workload represents a resolved Kubernetes workload.
type Workload struct {
	Name      string
	Namespace string
	Kind      string
}

type cacheKey struct {
	namespace string
	name      string
}

// WorkloadResolverConfig holds configuration for the workload resolver.
type WorkloadResolverConfig struct {
	LabelKeys []string
	CacheSize int
}

type workloadResolver struct {
	dynClient dynamic.Interface
	lru       *lru.Cache[cacheKey, *Workload]
	labelKeys []string
	log       logr.Logger
}

// NewWorkloadResolver creates a WorkloadResolver that uses the K8s dynamic client
// to walk owner references and find the top-level owning workload.
// Supports LRU caching and label-based workload name resolution.
func NewWorkloadResolver(
	dynClient dynamic.Interface,
	cfg WorkloadResolverConfig,
	log logr.Logger,
) WorkloadResolver {
	cacheSize := cfg.CacheSize
	if cacheSize <= 0 {
		cacheSize = 256
	}
	cache, _ := lru.New[cacheKey, *Workload](cacheSize)

	return &workloadResolver{
		dynClient: dynClient,
		lru:       cache,
		labelKeys: cfg.LabelKeys,
		log:       log.WithName("workload-resolver"),
	}
}

// FindWorkloadForPod returns the kind and name of the workload that owns a pod.
// An owner that is gone or not readable has a fallback, which is cached. Any
// other failed lookup is an error and is not cached, so that a short API server
// problem does not attribute the pod to the wrong workload for good.
func (r *workloadResolver) FindWorkloadForPod(
	ctx context.Context,
	name, namespace string,
) (string, string, error) {
	key := cacheKey{namespace: namespace, name: name}
	if w, ok := r.lru.Get(key); ok {
		return w.Kind, w.Name, nil
	}

	pod, err := r.dynClient.Resource(kindToGVR[KindPod]).
		Namespace(namespace).
		Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", "", fmt.Errorf("getting pod %s/%s: %w", namespace, name, err)
	}

	// Label-based resolution: check pod labels for workload name
	if workloadName, ok := r.findWorkloadNameFromLabels(pod.GetLabels()); ok {
		kind, err := r.findTopControllerKind(ctx, pod)
		if err != nil {
			return "", "", err
		}
		w := &Workload{Name: workloadName, Namespace: namespace, Kind: kind}
		r.lru.Add(key, w)
		return w.Kind, w.Name, nil
	}

	// Owner-reference-based resolution
	w, err := r.findPodOwner(ctx, pod)
	if ownerUnavailable(err) {
		w = &Workload{Name: pod.GetName(), Namespace: namespace, Kind: KindPod}
	} else if err != nil {
		return "", "", err
	}

	r.lru.Add(key, w)
	return w.Kind, w.Name, nil
}

// ownerUnavailable reports whether a lookup failed in a way a retry does not
// change: the owner is gone, its CRD is not installed, or RBAC does not allow it.
func ownerUnavailable(err error) bool {
	return apierrors.IsNotFound(err) || apierrors.IsForbidden(err)
}

func (r *workloadResolver) findWorkloadNameFromLabels(labels map[string]string) (string, bool) {
	if len(r.labelKeys) == 0 {
		return "", false
	}
	for _, key := range r.labelKeys {
		if val, ok := labels[key]; ok {
			return val, true
		}
	}
	return "", false
}

func (r *workloadResolver) findTopControllerKind(ctx context.Context, obj metav1.Object) (string, error) {
	ownerRef := metav1.GetControllerOfNoCopy(obj)
	if ownerRef == nil {
		return KindPod, nil
	}

	kind := ownerRef.Kind
	name := ownerRef.Name
	namespace := obj.GetNamespace()

	for {
		gvr, ok := kindToGVR[kind]
		if !ok {
			return kind, nil
		}

		next, err := r.dynClient.Resource(gvr).
			Namespace(namespace).
			Get(ctx, name, metav1.GetOptions{})
		if ownerUnavailable(err) {
			return kind, nil
		}
		if err != nil {
			return "", fmt.Errorf("getting %s %s/%s: %w", kind, namespace, name, err)
		}

		nextOwner := metav1.GetControllerOfNoCopy(next)
		if nextOwner == nil {
			return kind, nil
		}

		kind = nextOwner.Kind
		name = nextOwner.Name
	}
}

func (r *workloadResolver) findPodOwner(ctx context.Context, pod metav1.Object) (*Workload, error) {
	ownerRef := metav1.GetControllerOfNoCopy(pod)
	if ownerRef == nil {
		return &Workload{
			Name:      pod.GetName(),
			Namespace: pod.GetNamespace(),
			Kind:      KindPod,
		}, nil
	}

	namespace := pod.GetNamespace()

	switch ownerRef.Kind {
	case KindReplicaSet:
		rs, err := r.dynClient.Resource(kindToGVR[KindReplicaSet]).
			Namespace(namespace).
			Get(ctx, ownerRef.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("getting replicaset %s/%s: %w", namespace, ownerRef.Name, err)
		}

		if rsOwner := metav1.GetControllerOfNoCopy(rs); rsOwner != nil &&
			(rsOwner.Kind == KindDeployment || rsOwner.Kind == KindRollout) {
			return &Workload{
				Name:      rsOwner.Name,
				Namespace: namespace,
				Kind:      rsOwner.Kind,
			}, nil
		}

		return &Workload{
			Name:      ownerRef.Name,
			Namespace: namespace,
			Kind:      KindReplicaSet,
		}, nil

	case KindJob:
		job, err := r.dynClient.Resource(kindToGVR[KindJob]).
			Namespace(namespace).
			Get(ctx, ownerRef.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("getting job %s/%s: %w", namespace, ownerRef.Name, err)
		}
		if jobOwner := metav1.GetControllerOfNoCopy(job); jobOwner != nil &&
			jobOwner.Kind == KindCronJob {
			return &Workload{
				Name:      jobOwner.Name,
				Namespace: namespace,
				Kind:      KindCronJob,
			}, nil
		}
		return &Workload{
			Name:      ownerRef.Name,
			Namespace: namespace,
			Kind:      KindJob,
		}, nil

	case KindWorkflow:
		run := &Workload{Name: ownerRef.Name, Namespace: namespace, Kind: KindWorkflow}
		wf, err := r.dynClient.Resource(kindToGVR[KindWorkflow]).
			Namespace(namespace).
			Get(ctx, ownerRef.Name, metav1.GetOptions{})
		if ownerUnavailable(err) {
			return run, nil // another project's Workflow, or one already deleted
		}
		if err != nil {
			return nil, fmt.Errorf("getting workflow %s/%s: %w", namespace, ownerRef.Name, err)
		}
		if wfOwner := metav1.GetControllerOfNoCopy(wf); wfOwner != nil && wfOwner.Kind == KindCronWorkflow {
			return &Workload{Name: wfOwner.Name, Namespace: namespace, Kind: KindCronWorkflow}, nil
		}
		return run, nil

	default:
		return &Workload{
			Name:      ownerRef.Name,
			Namespace: namespace,
			Kind:      ownerRef.Kind,
		}, nil
	}
}
