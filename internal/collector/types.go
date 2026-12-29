package collector

// AllResourceTypes returns all defined resource types
func AllResourceTypes() []ResourceType {
	return []ResourceType{
		Pod, Deployment, StatefulSet, DaemonSet, Service,
		PersistentVolumeClaim, Event, Job, CronJob, ReplicationController,
		Ingress, NetworkPolicy, Endpoints, ServiceAccount, LimitRange,
		ResourceQuota, HorizontalPodAutoscaler, VerticalPodAutoscaler,
		Role, RoleBinding, ClusterRole, ClusterRoleBinding, PodDisruptionBudget,
		StorageClass, PersistentVolume, IngressClass, Node, NodeResource,
		Cluster, ContainerResource,
		Namespace, CSINode, Karpenter, KarpenterSettings, Datadog, ArgoRollouts, KedaScaledJob,
		KedaScaledObject, ClusterSnapshot, CSIDriver, CSIStorageCapacity,
		VolumeAttachment, KubeflowNotebook, VolcanoJob, SparkApplication, ScheduledSparkApplication,
		CNPGCluster,
		KyvernoPolicy, KyvernoPolicyReport, GatekeeperConstraintTemplate, GatekeeperConstraint,
		MigPartedConfig,
		ArgoCDApplication, ArgoCDApplicationSet,
		FluxGitRepository, FluxOCIRepository, FluxHelmRepository, FluxHelmChart, FluxBucket,
		FluxKustomization, FluxHelmRelease,
		FluxExternalArtifact, FluxAlert, FluxProvider, FluxReceiver, FluxInstance, FluxReport,
		FluxResourceSetInputProvider, FluxResourceSet,
		FluxImageRepository, FluxImagePolicy, FluxImageUpdateAutomation,
		FlaggerCanary, FlaggerMetricTemplate, FlaggerAlertProvider,
		RuntimeClass,
		WorkerDeployment,
		ExternalResource,
		CronWorkflow, ArgoWorkflow,
		CustomConfigMap,
	}
}

// GetResourceTypeFromString converts a string to the corresponding ResourceType
func GetResourceTypeFromString(typeStr string) ResourceType {
	for _, rt := range AllResourceTypes() {
		if rt.String() == typeStr {
			return rt
		}
	}
	return Unknown
}

// ExcludedPod identifies a pod to exclude from collection
type ExcludedPod struct {
	Namespace string
	Name      string
}

// ExcludedDeployment defines a deployment to exclude from collection
type ExcludedDeployment struct {
	Namespace string
	Name      string
}

// ExcludedStatefulSet defines a statefulset to exclude from collection
type ExcludedStatefulSet struct {
	Namespace string
	Name      string
}

// ExcludedDaemonSet defines a daemonset to exclude from collection
type ExcludedDaemonSet struct {
	Namespace string
	Name      string
}

// ExcludedService defines a service to exclude from collection
type ExcludedService struct {
	Namespace string
	Name      string
}

// ExcludedPVC defines a PVC to exclude from collection
type ExcludedPVC struct {
	Namespace string
	Name      string
}

// ExcludedEvent defines an event to exclude from collection
type ExcludedEvent struct {
	Namespace string
	Name      string
}

// ExcludedJob defines a job to exclude from collection
type ExcludedJob struct {
	Namespace string
	Name      string
}

// ExcludedCronJob defines a cronjob to exclude from collection
type ExcludedCronJob struct {
	Namespace string
	Name      string
}

// ExcludedReplicationController defines a replicationcontroller to exclude from collection
type ExcludedReplicationController struct {
	Namespace string
	Name      string
}

// ExcludedIngress defines an ingress to exclude from collection
type ExcludedIngress struct {
	Namespace string
	Name      string
}

// ExcludedNetworkPolicy defines a networkpolicy to exclude from collection
type ExcludedNetworkPolicy struct {
	Namespace string
	Name      string
}

// ExcludedEndpoint defines an endpoints resource to exclude from collection
type ExcludedEndpoint struct {
	Namespace string
	Name      string
}

// ExcludedServiceAccount defines a serviceaccount to exclude from collection
type ExcludedServiceAccount struct {
	Namespace string
	Name      string
}

// ExcludedLimitRange defines a limitrange to exclude from collection
type ExcludedLimitRange struct {
	Namespace string
	Name      string
}

// ExcludedResourceQuota defines a resourcequota to exclude from collection
type ExcludedResourceQuota struct {
	Namespace string
	Name      string
}

// ExcludedHPA defines a HPA to exclude from collection
type ExcludedHPA struct {
	Namespace string
	Name      string
}

// ExcludedVPA defines a VPA to exclude from collection
type ExcludedVPA struct {
	Namespace string
	Name      string
}

// ExcludedRole defines a Role to exclude from collection
type ExcludedRole struct {
	Namespace string
	Name      string
}

// ExcludedRoleBinding defines a RoleBinding to exclude from collection
type ExcludedRoleBinding struct {
	Namespace string
	Name      string
}

// ExcludedPDB defines a PodDisruptionBudget to exclude from collection
type ExcludedPDB struct {
	Namespace string
	Name      string
}

// ExcludedReplicaSet defines a replicaset to exclude from collection
type ExcludedReplicaSet struct {
	Namespace string
	Name      string
}

// ExcludedDatadogExtendedDaemonSetReplicaSet identifies an ExtendedDaemonSetReplicaSet to exclude
type ExcludedDatadogExtendedDaemonSetReplicaSet struct {
	// Namespace is the ExtendedDaemonSetReplicaSet's namespace
	Namespace string `json:"namespace"`

	// Name is the ExtendedDaemonSetReplicaSet's name
	Name string `json:"name"`
}

// ExcludedArgoRollout identifies an Argo Rollout to exclude
type ExcludedArgoRollout struct {
	// Namespace is the Argo Rollout's namespace
	Namespace string `json:"namespace"`

	// Name is the Argo Rollout's name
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

// ExcludedArgoCDApplication identifies an Argo CD Application to exclude
type ExcludedArgoCDApplication struct {
	// Namespace is the Argo CD Application's namespace
	Namespace string `json:"namespace"`

	// Name is the Argo CD Application's name
	Name string `json:"name"`
}

// ExcludedArgoCDApplicationSet identifies an Argo CD ApplicationSet to exclude
type ExcludedArgoCDApplicationSet struct {
	// Namespace is the Argo CD ApplicationSet's namespace
	Namespace string `json:"namespace"`

	// Name is the Argo CD ApplicationSet's name
	Name string `json:"name"`
}

// ExcludedCNPGCluster identifies a CloudNativePG cluster to exclude from collection
type ExcludedCNPGCluster struct {
	// Namespace is the CNPG cluster's namespace
	Namespace string `json:"namespace"`

	// Name is the CNPG cluster's name
	Name string `json:"name"`
}

// ExcludedCronWorkflow identifies an Argo CronWorkflow to exclude, with its runs
type ExcludedCronWorkflow struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedWorkerDeployment identifies a Cursor WorkerDeployment to exclude
type ExcludedWorkerDeployment struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxGitRepository identifies a FluxCD GitRepository to exclude
type ExcludedFluxGitRepository struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxOCIRepository identifies a FluxCD OCIRepository to exclude
type ExcludedFluxOCIRepository struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxHelmRepository identifies a FluxCD HelmRepository to exclude
type ExcludedFluxHelmRepository struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxHelmChart identifies a FluxCD HelmChart to exclude
type ExcludedFluxHelmChart struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxBucket identifies a FluxCD Bucket to exclude
type ExcludedFluxBucket struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxKustomization identifies a FluxCD Kustomization to exclude
type ExcludedFluxKustomization struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxHelmRelease identifies a FluxCD HelmRelease to exclude
type ExcludedFluxHelmRelease struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxExternalArtifact identifies a FluxCD ExternalArtifact to exclude
type ExcludedFluxExternalArtifact struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxAlert identifies a FluxCD Alert to exclude
type ExcludedFluxAlert struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxProvider identifies a FluxCD Provider to exclude
type ExcludedFluxProvider struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxReceiver identifies a FluxCD Receiver to exclude
type ExcludedFluxReceiver struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxInstance identifies a Flux Operator FluxInstance to exclude
type ExcludedFluxInstance struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxReport identifies a Flux Operator FluxReport to exclude
type ExcludedFluxReport struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxResourceSetInputProvider identifies a Flux Operator ResourceSetInputProvider to exclude
type ExcludedFluxResourceSetInputProvider struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxResourceSet identifies a Flux Operator ResourceSet to exclude
type ExcludedFluxResourceSet struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxImageRepository identifies a FluxCD ImageRepository to exclude
type ExcludedFluxImageRepository struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxImagePolicy identifies a FluxCD ImagePolicy to exclude
type ExcludedFluxImagePolicy struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFluxImageUpdateAutomation identifies a FluxCD ImageUpdateAutomation to exclude
type ExcludedFluxImageUpdateAutomation struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFlaggerResource identifies a Flagger object to exclude from
// collection. One shape serves all three Flagger kinds because one collector
// does -- see FlaggerResourceCollector. The per-kind aliases below name the
// kind each CollectionPolicy list belongs to, and give a future kind-specific
// shape somewhere to land.
type ExcludedFlaggerResource struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ExcludedFlaggerCanary identifies a Flagger Canary to exclude
type ExcludedFlaggerCanary = ExcludedFlaggerResource

// ExcludedFlaggerMetricTemplate identifies a Flagger MetricTemplate to exclude
type ExcludedFlaggerMetricTemplate = ExcludedFlaggerResource

// ExcludedFlaggerAlertProvider identifies a Flagger AlertProvider to exclude
type ExcludedFlaggerAlertProvider = ExcludedFlaggerResource

// ExcludedRuntimeClass identifies a RuntimeClass to exclude from collection.
// RuntimeClasses are cluster-scoped, so the name alone identifies one.
type ExcludedRuntimeClass struct {
	Name string `json:"name"`
}
