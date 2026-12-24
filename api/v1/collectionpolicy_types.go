// api/v1/collectionpolicy_types.go
package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// CollectionPolicySpec defines the desired state of CollectionPolicy
type CollectionPolicySpec struct {
	// TargetSelector specifies which resources to collect
	TargetSelector TargetSelector `json:"targetSelector,omitempty"`

	// Exclusions specifies resources to exclude from collection
	Exclusions Exclusions `json:"exclusions,omitempty"`

	// Policies defines collection behavior
	Policies Policies `json:"policies,omitempty"`
}

// TargetSelector specifies which resources to collect
type TargetSelector struct {
	// Namespaces to watch (empty means all)
	Namespaces []string `json:"namespaces,omitempty"`

	// Labels to select
	Labels map[string]string `json:"labels,omitempty"`
}

// Exclusions specifies resources to exclude from collection
type Exclusions struct {
	// ExcludedNamespaces are namespaces to exclude from collection
	ExcludedNamespaces []string `json:"excludedNamespaces,omitempty"`

	// ExcludedNodes are nodes to exclude from collection
	ExcludedNodes []string `json:"excludedNodes,omitempty"`

	// ExcludedLabels are label selectors to exclude
	ExcludedLabels map[string]string `json:"excludedLabels,omitempty"`

	// Workload Exclusions
	ExcludedPods                   []ExcludedPod                   `json:"excludedPods,omitempty"`
	ExcludedDeployments            []ExcludedDeployment            `json:"excludedDeployments,omitempty"`
	ExcludedStatefulSets           []ExcludedStatefulSet           `json:"excludedStatefulSets,omitempty"`
	ExcludedDaemonSets             []ExcludedDaemonSet             `json:"excludedDaemonSets,omitempty"`
	ExcludedReplicationControllers []ExcludedReplicationController `json:"excludedReplicationControllers,omitempty"`
	ExcludedJobs                   []ExcludedJob                   `json:"excludedJobs,omitempty"`
	ExcludedCronJobs               []ExcludedCronJob               `json:"excludedCronJobs,omitempty"`

	// Service-Related Exclusions
	ExcludedServices        []ExcludedService       `json:"excludedServices,omitempty"`
	ExcludedEndpoints       []ExcludedEndpoint      `json:"excludedEndpoints,omitempty"`
	ExcludedIngresses       []ExcludedIngress       `json:"excludedIngresses,omitempty"`
	ExcludedIngressClasses  []string                `json:"excludedIngressClasses,omitempty"`
	ExcludedNetworkPolicies []ExcludedNetworkPolicy `json:"excludedNetworkPolicies,omitempty"`

	// Configuration Exclusions
	ExcludedConfigMaps      []ExcludedConfigMap      `json:"excludedConfigMaps,omitempty"`
	ExcludedSecrets         []ExcludedSecret         `json:"excludedSecrets,omitempty"`
	ExcludedServiceAccounts []ExcludedServiceAccount `json:"excludedServiceAccounts,omitempty"`

	// Storage Exclusions
	ExcludedPVCs           []ExcludedPVC `json:"excludedPVCs,omitempty"`
	ExcludedPVs            []string      `json:"excludedPVs,omitempty"`
	ExcludedStorageClasses []string      `json:"excludedStorageClasses,omitempty"`

	// RBAC Exclusions
	ExcludedRoles               []ExcludedRole        `json:"excludedRoles,omitempty"`
	ExcludedRoleBindings        []ExcludedRoleBinding `json:"excludedRoleBindings,omitempty"`
	ExcludedClusterRoles        []string              `json:"excludedClusterRoles,omitempty"`
	ExcludedClusterRoleBindings []string              `json:"excludedClusterRoleBindings,omitempty"`

	// Resource Management Exclusions
	ExcludedResourceQuotas []ExcludedResourceQuota `json:"excludedResourceQuotas,omitempty"`
	ExcludedLimitRanges    []ExcludedLimitRange    `json:"excludedLimitRanges,omitempty"`
	ExcludedHPAs           []ExcludedHPA           `json:"excludedHPAs,omitempty"`
	ExcludedVPAs           []ExcludedVPA           `json:"excludedVPAs,omitempty"`
	ExcludedPDBs           []ExcludedPDB           `json:"excludedPDBs,omitempty"`
	ExcludedPSPs           []string                `json:"excludedPSPs,omitempty"`

	// Custom Resource Exclusions
	ExcludedCRDs            []string                 `json:"excludedCRDs,omitempty"`
	ExcludedCustomResources []ExcludedCustomResource `json:"excludedCustomResources,omitempty"`
	ExcludedCRDGroups       []string                 `json:"excludedCRDGroups,omitempty"`

	// Event Exclusions
	ExcludedEvents []ExcludedEvent `json:"excludedEvents,omitempty"`

	// Keda Exclusions
	ExcludedScaledObjects []ExcludedScaledObject `json:"excludedScaledObjects,omitempty"`
	ExcludedScaledJobs    []ExcludedScaledJob    `json:"excludedScaledJobs,omitempty"`

	// CSI Exclusions
	ExcludedCSIDrivers           []string                     `json:"excludedCSIDrivers,omitempty"`
	ExcludedCSIStorageCapacities []ExcludedCSIStorageCapacity `json:"excludedCSIStorageCapacities,omitempty"`
	ExcludedVolumeAttachments    []string                     `json:"excludedVolumeAttachments,omitempty"`

	// RuntimeClass Exclusions (cluster-scoped, so names only)
	ExcludedRuntimeClasses []string `json:"excludedRuntimeClasses,omitempty"`

	// Kubeflow Notebooks Exclusions
	ExcludedKubeflowNotebooks []ExcludedKubeflowNotebook `json:"excludedKubeflowNotebooks,omitempty"`

	// VolcanoJobs Exclusions
	ExcludedVolcanoJobs []ExcludedVolcanoJob `json:"excludedVolcanoJobs,omitempty"`

	// Spark Applications Exclusions
	ExcludedSparkApplications          []ExcludedSparkApplication          `json:"excludedSparkApplications,omitempty"`
	ExcludedScheduledSparkApplications []ExcludedScheduledSparkApplication `json:"excludedScheduledSparkApplications,omitempty"`

	// CloudNativePG Exclusions
	ExcludedCNPGClusters []ExcludedCNPGCluster `json:"excludedCNPGClusters,omitempty"`

	// Cursor WorkerDeployment (workers.cursor.com) Exclusions
	ExcludedWorkerDeployments []ExcludedWorkerDeployment `json:"excludedWorkerDeployments,omitempty"`

	// Argo Workflows CronWorkflow Exclusions, with the Workflows they start
	ExcludedCronWorkflows []ExcludedCronWorkflow `json:"excludedCronWorkflows,omitempty"`

	// Argo CD Exclusions
	ExcludedArgoCDApplications    []ExcludedArgoCDApplication    `json:"excludedArgoCDApplications,omitempty"`
	ExcludedArgoCDApplicationSets []ExcludedArgoCDApplicationSet `json:"excludedArgoCDApplicationSets,omitempty"`

	// FluxCD Exclusions -- full-explorer kinds
	ExcludedFluxGitRepositories  []ExcludedFluxGitRepository  `json:"excludedFluxGitRepositories,omitempty"`
	ExcludedFluxOCIRepositories  []ExcludedFluxOCIRepository  `json:"excludedFluxOCIRepositories,omitempty"`
	ExcludedFluxHelmRepositories []ExcludedFluxHelmRepository `json:"excludedFluxHelmRepositories,omitempty"`
	ExcludedFluxHelmCharts       []ExcludedFluxHelmChart      `json:"excludedFluxHelmCharts,omitempty"`
	ExcludedFluxBuckets          []ExcludedFluxBucket         `json:"excludedFluxBuckets,omitempty"`
	ExcludedFluxKustomizations   []ExcludedFluxKustomization  `json:"excludedFluxKustomizations,omitempty"`
	ExcludedFluxHelmReleases     []ExcludedFluxHelmRelease    `json:"excludedFluxHelmReleases,omitempty"`

	// FluxCD Exclusions -- collector-only kinds
	ExcludedFluxExternalArtifacts         []ExcludedFluxExternalArtifact         `json:"excludedFluxExternalArtifacts,omitempty"`
	ExcludedFluxAlerts                    []ExcludedFluxAlert                    `json:"excludedFluxAlerts,omitempty"`
	ExcludedFluxProviders                 []ExcludedFluxProvider                 `json:"excludedFluxProviders,omitempty"`
	ExcludedFluxReceivers                 []ExcludedFluxReceiver                 `json:"excludedFluxReceivers,omitempty"`
	ExcludedFluxInstances                 []ExcludedFluxInstance                 `json:"excludedFluxInstances,omitempty"`
	ExcludedFluxReports                   []ExcludedFluxReport                   `json:"excludedFluxReports,omitempty"`
	ExcludedFluxResourceSetInputProviders []ExcludedFluxResourceSetInputProvider `json:"excludedFluxResourceSetInputProviders,omitempty"`
	ExcludedFluxResourceSets              []ExcludedFluxResourceSet              `json:"excludedFluxResourceSets,omitempty"`
	ExcludedFluxImageRepositories         []ExcludedFluxImageRepository          `json:"excludedFluxImageRepositories,omitempty"`
	ExcludedFluxImagePolicies             []ExcludedFluxImagePolicy              `json:"excludedFluxImagePolicies,omitempty"`
	ExcludedFluxImageUpdateAutomations    []ExcludedFluxImageUpdateAutomation    `json:"excludedFluxImageUpdateAutomations,omitempty"`

	// Flagger Exclusions
	ExcludedFlaggerCanaries        []ExcludedFlaggerCanary         `json:"excludedFlaggerCanaries,omitempty"`
	ExcludedFlaggerMetricTemplates []ExcludedFlaggerMetricTemplate `json:"excludedFlaggerMetricTemplates,omitempty"`
	ExcludedFlaggerAlertProviders  []ExcludedFlaggerAlertProvider  `json:"excludedFlaggerAlertProviders,omitempty"`
}

// Common exclusion patterns

// NamespacedResource represents the common fields for namespace-scoped resources
type NamespacedResource struct {
	// Namespace is the resource's namespace
	Namespace string `json:"namespace"`

	// Name is the resource's name
	Name string `json:"name"`
}

// Workload exclusion types

// ExcludedPod identifies a pod to exclude
type ExcludedPod struct {
	// Namespace is the pod's namespace
	Namespace string `json:"namespace"`

	// Name is the pod's name
	Name string `json:"name"`
}

// ExcludedDeployment identifies a deployment to exclude
type ExcludedDeployment struct {
	// Namespace is the deployment's namespace
	Namespace string `json:"namespace"`

	// Name is the deployment's name
	Name string `json:"name"`
}

// ExcludedStatefulSet identifies a statefulset to exclude
type ExcludedStatefulSet struct {
	// Namespace is the statefulset's namespace
	Namespace string `json:"namespace"`

	// Name is the statefulset's name
	Name string `json:"name"`
}

// ExcludedDaemonSet identifies a daemonset to exclude
type ExcludedDaemonSet struct {
	// Namespace is the daemonset's namespace
	Namespace string `json:"namespace"`

	// Name is the daemonset's name
	Name string `json:"name"`
}

// ExcludedReplicationController identifies a replication controller to exclude
type ExcludedReplicationController struct {
	// Namespace is the replication controller's namespace
	Namespace string `json:"namespace"`

	// Name is the replication controller's name
	Name string `json:"name"`
}

// ExcludedJob identifies a job to exclude
type ExcludedJob struct {
	// Namespace is the job's namespace
	Namespace string `json:"namespace"`

	// Name is the job's name
	Name string `json:"name"`
}

// ExcludedCronJob identifies a cronjob to exclude
type ExcludedCronJob struct {
	// Namespace is the cronjob's namespace
	Namespace string `json:"namespace"`

	// Name is the cronjob's name
	Name string `json:"name"`
}

// Service-related exclusion types

// ExcludedService identifies a service to exclude
type ExcludedService struct {
	// Namespace is the service's namespace
	Namespace string `json:"namespace"`

	// Name is the service's name
	Name string `json:"name"`
}

// ExcludedEndpoint identifies an endpoint to exclude
type ExcludedEndpoint struct {
	// Namespace is the endpoint's namespace
	Namespace string `json:"namespace"`

	// Name is the endpoint's name
	Name string `json:"name"`
}

// ExcludedIngress identifies an ingress to exclude
type ExcludedIngress struct {
	// Namespace is the ingress's namespace
	Namespace string `json:"namespace"`

	// Name is the ingress's name
	Name string `json:"name"`
}

// ExcludedNetworkPolicy identifies a network policy to exclude
type ExcludedNetworkPolicy struct {
	// Namespace is the network policy's namespace
	Namespace string `json:"namespace"`

	// Name is the network policy's name
	Name string `json:"name"`
}

// Configuration exclusion types

// ExcludedConfigMap identifies a configmap to exclude
type ExcludedConfigMap struct {
	// Namespace is the configmap's namespace
	Namespace string `json:"namespace"`

	// Name is the configmap's name
	Name string `json:"name"`
}

// ExcludedSecret identifies a secret to exclude
type ExcludedSecret struct {
	// Namespace is the secret's namespace
	Namespace string `json:"namespace"`

	// Name is the secret's name
	Name string `json:"name"`
}

// ExcludedServiceAccount identifies a service account to exclude
type ExcludedServiceAccount struct {
	// Namespace is the service account's namespace
	Namespace string `json:"namespace"`

	// Name is the service account's name
	Name string `json:"name"`
}

// Storage exclusion types

// ExcludedPVC identifies a persistent volume claim to exclude
type ExcludedPVC struct {
	// Namespace is the persistent volume claim's namespace
	Namespace string `json:"namespace"`

	// Name is the persistent volume claim's name
	Name string `json:"name"`
}

// RBAC exclusion types

// ExcludedRole identifies a role to exclude
type ExcludedRole struct {
	// Namespace is the role's namespace
	Namespace string `json:"namespace"`

	// Name is the role's name
	Name string `json:"name"`
}

// ExcludedRoleBinding identifies a role binding to exclude
type ExcludedRoleBinding struct {
	// Namespace is the role binding's namespace
	Namespace string `json:"namespace"`

	// Name is the role binding's name
	Name string `json:"name"`
}

// Resource management exclusion types

// ExcludedResourceQuota identifies a resource quota to exclude
type ExcludedResourceQuota struct {
	// Namespace is the resource quota's namespace
	Namespace string `json:"namespace"`

	// Name is the resource quota's name
	Name string `json:"name"`
}

// ExcludedLimitRange identifies a limit range to exclude
type ExcludedLimitRange struct {
	// Namespace is the limit range's namespace
	Namespace string `json:"namespace"`

	// Name is the limit range's name
	Name string `json:"name"`
}

// ExcludedHPA identifies a horizontal pod autoscaler to exclude
type ExcludedHPA struct {
	// Namespace is the horizontal pod autoscaler's namespace
	Namespace string `json:"namespace"`

	// Name is the horizontal pod autoscaler's name
	Name string `json:"name"`
}

// ExcludedVPA identifies a vertical pod autoscaler to exclude
type ExcludedVPA struct {
	// Namespace is the vertical pod autoscaler's namespace
	Namespace string `json:"namespace"`

	// Name is the vertical pod autoscaler's name
	Name string `json:"name"`
}

// ExcludedPDB identifies a pod disruption budget to exclude
type ExcludedPDB struct {
	// Namespace is the pod disruption budget's namespace
	Namespace string `json:"namespace"`

	// Name is the pod disruption budget's name
	Name string `json:"name"`
}

// Custom resource exclusion types

// ExcludedCustomResource identifies a custom resource to exclude
type ExcludedCustomResource struct {
	// Group is the API group of the custom resource
	Group string `json:"group"`

	// Version is the API version of the custom resource
	Version string `json:"version"`

	// Kind is the kind of the custom resource
	Kind string `json:"kind"`

	// Namespace is the custom resource's namespace
	Namespace string `json:"namespace"`

	// Name is the custom resource's name
	Name string `json:"name"`
}

// Event exclusion types

// ExcludedEvent identifies an event to exclude
type ExcludedEvent struct {
	// Namespace is the event's namespace
	Namespace string `json:"namespace"`

	// Name of the event
	Name string `json:"name"`
}

// Keda exclusion types

// ExcludedScaledObject identifies a KEDA scaled object to exclude
type ExcludedScaledObject struct {
	// Namespace is the scaled object's namespace
	Namespace string `json:"namespace"`

	// Name is the scaled object
	Name string `json:"name"`
}

// ExcludedScaledJob identifies a KEDA scaled job to exclude
type ExcludedScaledJob struct {
	// Namespace is the scaled job's namespace
	Namespace string `json:"namespace"`

	// Name is the scaled job
	Name string `json:"name"`
}

// ExcludedCSIStorageCapacity identifies a CSIStorageCapacity to exclude
type ExcludedCSIStorageCapacity struct {
	// Namespace is the CSIStorageCapacity's namespace
	Namespace string `json:"namespace"`

	// Name is the CSIStorageCapacity's name
	Name string `json:"name"`
}

// ExcludedKubeflowNotebook identifies a Kubeflow Notebook to exclude
type ExcludedKubeflowNotebook struct {
	// Namespace is the Kubeflow Notebook's namespace
	Namespace string `json:"namespace"`

	// Name is the Kubeflow Notebook's name
	Name string `json:"name"`
}

// ExcludedVolcanoJob identifies a Volcano Job to exclude
type ExcludedVolcanoJob struct {
	// Namespace is the Volcano Job's namespace
	Namespace string `json:"namespace"`

	// Name is the Volcano Job's name
	Name string `json:"name"`
}

// ExcludedSparkApplication identifies a Spark Application to exclude
type ExcludedSparkApplication struct {
	// Namespace is the Spark Application's namespace
	Namespace string `json:"namespace"`

	// Name is the Spark Application's name
	Name string `json:"name"`
}

// ExcludedScheduledSparkApplication identifies a Scheduled Spark Application to exclude
type ExcludedScheduledSparkApplication struct {
	// Namespace is the Scheduled Spark Application's namespace
	Namespace string `json:"namespace"`

	// Name is the Scheduled Spark Application's name
	Name string `json:"name"`
}

// ExcludedCNPGCluster identifies a CloudNativePG cluster to exclude from collection
type ExcludedCNPGCluster struct {
	// Namespace is the CNPG cluster's namespace
	Namespace string `json:"namespace"`

	// Name is the CNPG cluster's name
	Name string `json:"name"`
}

// ExcludedWorkerDeployment identifies a Cursor WorkerDeployment to exclude from collection
type ExcludedWorkerDeployment struct {
	// Namespace is the WorkerDeployment's namespace
	Namespace string `json:"namespace"`

	// Name is the WorkerDeployment's name
	Name string `json:"name"`
}

// ExcludedCronWorkflow identifies an Argo CronWorkflow to exclude from collection
type ExcludedCronWorkflow struct {
	// Namespace is the CronWorkflow's namespace
	Namespace string `json:"namespace"`

	// Name is the CronWorkflow's name
	Name string `json:"name"`
}

// ExcludedArgoCDApplication identifies an Argo CD Application to exclude from collection
type ExcludedArgoCDApplication struct {
	// Namespace is the Argo CD Application's namespace
	Namespace string `json:"namespace"`

	// Name is the Argo CD Application's name
	Name string `json:"name"`
}

// ExcludedArgoCDApplicationSet identifies an Argo CD ApplicationSet to exclude from collection
type ExcludedArgoCDApplicationSet struct {
	// Namespace is the Argo CD ApplicationSet's namespace
	Namespace string `json:"namespace"`

	// Name is the Argo CD ApplicationSet's name
	Name string `json:"name"`
}

// ExcludedFluxGitRepository identifies a FluxCD GitRepository to exclude from collection
type ExcludedFluxGitRepository struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxOCIRepository identifies a FluxCD OCIRepository to exclude from collection
type ExcludedFluxOCIRepository struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxHelmRepository identifies a FluxCD HelmRepository to exclude from collection
type ExcludedFluxHelmRepository struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxHelmChart identifies a FluxCD HelmChart to exclude from collection
type ExcludedFluxHelmChart struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxBucket identifies a FluxCD Bucket to exclude from collection
type ExcludedFluxBucket struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxKustomization identifies a FluxCD Kustomization to exclude from collection
type ExcludedFluxKustomization struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxHelmRelease identifies a FluxCD HelmRelease to exclude from collection
type ExcludedFluxHelmRelease struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxExternalArtifact identifies a FluxCD ExternalArtifact to exclude from collection
type ExcludedFluxExternalArtifact struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxAlert identifies a FluxCD Alert to exclude from collection
type ExcludedFluxAlert struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxProvider identifies a FluxCD Provider to exclude from collection
type ExcludedFluxProvider struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxReceiver identifies a FluxCD Receiver to exclude from collection
type ExcludedFluxReceiver struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxInstance identifies a Flux Operator FluxInstance to exclude from collection
type ExcludedFluxInstance struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxReport identifies a Flux Operator FluxReport to exclude from collection
type ExcludedFluxReport struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxResourceSetInputProvider identifies a Flux Operator ResourceSetInputProvider to exclude from collection
type ExcludedFluxResourceSetInputProvider struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxResourceSet identifies a Flux Operator ResourceSet to exclude from collection
type ExcludedFluxResourceSet struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxImageRepository identifies a FluxCD ImageRepository to exclude from collection
type ExcludedFluxImageRepository struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxImagePolicy identifies a FluxCD ImagePolicy to exclude from collection
type ExcludedFluxImagePolicy struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxImageUpdateAutomation identifies a FluxCD ImageUpdateAutomation to exclude from collection
type ExcludedFluxImageUpdateAutomation struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFlaggerCanary identifies a Flagger Canary to exclude from collection
type ExcludedFlaggerCanary struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFlaggerMetricTemplate identifies a Flagger MetricTemplate to exclude from collection
type ExcludedFlaggerMetricTemplate struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFlaggerAlertProvider identifies a Flagger AlertProvider to exclude from collection
type ExcludedFlaggerAlertProvider struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// Policies defines collection behavior
type Policies struct {
	// KubeContextName is the name of the current context being used to apply the installation yaml
	KubeContextName string `json:"kubeContextName,omitempty"`

	// DakrURL is the URL of the Dakr service
	DakrURL string `json:"dakrURL,omitempty"`

	// ClusterToken is the token used to authenticate as a cluster
	ClusterToken string `json:"clusterToken,omitempty"`

	// PATToken is the Personal Access Token used for automatic cluster token exchange
	// If ClusterToken is not provided but PATToken is, the system will exchange it for a cluster token
	PATToken string `json:"patToken,omitempty"`

	// DisableGpuMetrics disables collection of GPU metrics
	// These metrics include GPU utilization, memory usage, and temperature
	// Default is false, meaning metrics are collected by default
	// +optional
	DisableGPUMetrics bool `json:"disableGpuMetrics,omitempty"`

	// Frequency is how often to collect resource usage metrics
	Frequency string `json:"frequency,omitempty"`

	// BufferSize is the size of the sender buffer
	BufferSize int `json:"bufferSize,omitempty"`

	// NumResourceProcessors is the number of goroutines to process collected resources
	// +optional
	NumResourceProcessors *int `json:"numResourceProcessors,omitempty"`

	// MaskSecretData determines whether to redact secret values
	MaskSecretData bool `json:"maskSecretData,omitempty"`

	// EnvVarCollection controls whether container environment variables are
	// sent to Dakr. "enabled" (the default, also when empty) sends objects as
	// the Kubernetes API returns them. "disabled" removes env, envFrom and the
	// other env-var fields from every collected object (pods, every workload's
	// pod template, and CRDs) before it leaves the cluster.
	// +kubebuilder:validation:Enum=enabled;disabled
	// +optional
	EnvVarCollection string `json:"envVarCollection,omitempty"`

	// NodeMetricsInterval is how often to collect node metrics (defaults to 6x regular frequency)
	NodeMetricsInterval string `json:"nodeMetricsInterval,omitempty"`

	// NodeMetricsConcurrency bounds how many nodes' metrics are collected in
	// parallel per sweep (defaults to 20). Collecting them serially made a
	// large, high-churn fleet's sweep time scale with node count instead of
	// the slowest single network call, smearing a single sweep's node
	// timestamps across multiple wall-clock minutes — see
	// https://github.com/devzero-inc/services/issues/9410. The default is a
	// starting point, not empirically load-tested against very large
	// fleets; raise it for clusters with hundreds of nodes, but note it
	// interacts with NodemonRequestTimeout/KubeletFallbackTimeout below —
	// worst-case sweep time is roughly
	// ceil(nodeCount/NodeMetricsConcurrency) * (slowest per-node timeout).
	// A string integer (e.g. "20") rather than a typed number, deliberately
	// matching NodemonRequestTimeout/KubeletFallbackTimeout's shape below:
	// parsing is deferred to the controller, which logs a malformed value
	// instead of silently falling back to the default.
	// +optional
	NodeMetricsConcurrency string `json:"nodeMetricsConcurrency,omitempty"`

	// NodemonRequestTimeout bounds each HTTP call from the controller to a
	// node's nodemon pod (defaults to 15s). A Go duration string (e.g.
	// "15s", "10s").
	// +optional
	NodemonRequestTimeout string `json:"nodemonRequestTimeout,omitempty"`

	// KubeletFallbackTimeout bounds each call to the kubelet Summary API
	// (via the API server's node-proxy subresource), used as a metrics
	// fallback for nodes with no nodemon pod (defaults to 15s). This call
	// had no timeout at all before this field was introduced — a hung
	// apiserver/kubelet-proxy response could occupy a collection worker
	// indefinitely. A Go duration string (e.g. "15s", "10s").
	// +optional
	KubeletFallbackTimeout string `json:"kubeletFallbackTimeout,omitempty"`

	// SchedulerMetricsScrapeInterval bounds how often the SchedulerMetrics
	// collector scrapes dz-scheduler's /metrics endpoint (defaults to 60s --
	// see collector.DefaultSchedulerMetricsScrapeInterval's doc comment for
	// why). A Go duration string (e.g. "60s", "30s").
	// +optional
	SchedulerMetricsScrapeInterval string `json:"schedulerMetricsScrapeInterval,omitempty"`

	// KEDAMetricsEndpoint is the full URL of the KEDA operator /metrics endpoint
	// that the KedaScalerMetrics collector scrapes. Defaults to
	// collector.DefaultKedaMetricsEndpoint (KEDA in the devzero-system namespace).
	// Override only when KEDA runs in a different namespace or on a different port.
	// +optional
	KEDAMetricsEndpoint string `json:"kedaMetricsEndpoint,omitempty"`

	// ClusterSnapshotInterval is how often to take cluster snapshots (defaults to 3h)
	ClusterSnapshotInterval string `json:"clusterSnapshotInterval,omitempty"`

	// WatchedCRDs is a list of custom resource definitions to explicitly watch
	WatchedCRDs []string `json:"watchedCRDs,omitempty"`

	// DisabledCollectors is a list of collector types to completely disable, by their
	// canonical names, e.g. "pod", "deployment", "stateful_set", "daemon_set", "service",
	// "node", "event", "persistent_volume", "persistent_volume_claim",
	// "custom_resource_definition", "keda_scaled_job", "keda_scaled_object".
	// The legacy spellings "statefulset", "daemonset", "persistentvolume",
	// "persistentvolumeclaim", "crd", "scaledjob" and "scaledobject" are still accepted
	// and mean the same collectors.
	DisabledCollectors []string `json:"disabledCollectors,omitempty"`

	// MigPartedConfigMapName is the name of the NVIDIA mig-parted ConfigMap to
	// collect (defaults to "default-mig-parted-config")
	// +optional
	MigPartedConfigMapName string `json:"migPartedConfigMapName,omitempty"`

	// MigPartedConfigMapNamespace is the namespace of the NVIDIA mig-parted
	// ConfigMap (defaults to "gpu-operator")
	// +optional
	MigPartedConfigMapNamespace string `json:"migPartedConfigMapNamespace,omitempty"`
}

// CollectionPolicyStatus defines the observed state of CollectionPolicy
type CollectionPolicyStatus struct {
	// Conditions represents the latest available observations of the policy's state
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// CollectedResources is the count of resources being collected
	CollectedResources int `json:"collectedResources,omitempty"`

	// LastUpdated is when the policy was last updated
	LastUpdated metav1.Time `json:"lastUpdated,omitempty"`

	// ActiveCollectors is a list of currently active collectors
	ActiveCollectors []string `json:"activeCollectors,omitempty"`

	// BufferSize is the current buffer size in use
	CurrentBufferSize int `json:"currentBufferSize,omitempty"`

	// BufferUsage is the percentage of buffer currently in use
	BufferUsage int `json:"bufferUsage,omitempty"`

	// LastSuccessfulDakrConnection is when the last successful connection to Dakr occurred
	LastSuccessfulDakrConnection metav1.Time `json:"lastSuccessfulDakrConnection,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:printcolumn:name="Active Collectors",type="integer",JSONPath=".status.activeCollectors"
//+kubebuilder:printcolumn:name="Buffer Usage",type="integer",JSONPath=".status.bufferUsage"
//+kubebuilder:printcolumn:name="Last Updated",type="date",JSONPath=".status.lastUpdated"

// CollectionPolicy is the Schema for the collectionpolicies API
type CollectionPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   CollectionPolicySpec   `json:"spec,omitempty"`
	Status CollectionPolicyStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// CollectionPolicyList contains a list of CollectionPolicy
type CollectionPolicyList struct {
	metav1.TypeMeta `                   json:",inline"`
	metav1.ListMeta `                   json:"metadata,omitempty"`
	Items           []CollectionPolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(&CollectionPolicy{}, &CollectionPolicyList{})
}
