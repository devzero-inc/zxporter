/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"go.uber.org/zap"
	apiextensionsclientset "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	monitoringv1 "github.com/devzero-inc/zxporter/api/v1"
	kedaclient "github.com/kedacore/keda/v2/pkg/generated/clientset/versioned"
	metricsv1 "k8s.io/metrics/pkg/client/clientset/versioned"

	gen "github.com/devzero-inc/zxporter/gen/api/v1"
	"github.com/devzero-inc/zxporter/internal/collector"
	"github.com/devzero-inc/zxporter/internal/collector/provider"
	"github.com/devzero-inc/zxporter/internal/collector/snap"
	"github.com/devzero-inc/zxporter/internal/health"
	telemetry_logger "github.com/devzero-inc/zxporter/internal/logger"
	"github.com/devzero-inc/zxporter/internal/server"
	"github.com/devzero-inc/zxporter/internal/transport"
	"github.com/devzero-inc/zxporter/internal/util"
	"github.com/devzero-inc/zxporter/internal/version"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
)

// CollectionPolicyReconciler reconciles a CollectionPolicy object
type CollectionPolicyReconciler struct {
	client.Client
	Scheme            *runtime.Scheme
	Log               logr.Logger
	KEDAClient        *kedaclient.Clientset
	K8sClient         *kubernetes.Clientset
	DynamicClient     *dynamic.DynamicClient
	MetadataClient    metadata.Interface
	DiscoveryClient   *discovery.DiscoveryClient
	DakrClient        transport.DakrClient
	ApiExtensions     *apiextensionsclientset.Clientset
	CollectionManager *collector.CollectionManager
	MpaServer         *server.MpaServer
	Sender            transport.DirectSender
	TelemetrySender   *transport.TelemetrySender
	TelemetryMetrics  *collector.TelemetryMetrics
	TelemetryLogger   telemetry_logger.Logger
	ZapLogger         *zap.Logger
	IsRunning         bool
	CurrentPolicyHash string
	CurrentConfig     *PolicyConfig
	RestartInProgress bool
	MpaServerPort     int
	HealthManager     *health.HealthManager

	// pendingCollectors tracks collector factories that were skipped due to CRD unavailability
	// and should be retried periodically
	pendingCollectors []pendingCollector
	pendingMu         sync.Mutex

	// OOM reconciler for periodic sweep of missed OOM events
	oomReconciler       *collector.OOMReconciler
	oomReconcilerCancel context.CancelFunc

	// stripEnvVars mirrors CurrentConfig.DisableEnvVarCollection for the
	// resource-processing goroutines, which read it on every batch while a
	// reconcile may be replacing CurrentConfig.
	stripEnvVars atomic.Bool
}

// pendingCollector represents a collector that was unavailable at registration time
// and should be retried when its CRD becomes available
type pendingCollector struct {
	name    collector.ResourceType
	factory func() collector.ResourceCollector
}

// PolicyConfig holds the current configuration
type PolicyConfig struct {
	TargetNamespaces                   []string
	ExcludedNamespaces                 []string
	ExcludedPods                       []collector.ExcludedPod
	ExcludedDeployments                []collector.ExcludedDeployment
	ExcludedStatefulSets               []collector.ExcludedStatefulSet
	ExcludedDaemonSets                 []collector.ExcludedDaemonSet
	ExcludedServices                   []collector.ExcludedService
	ExcludedPVCs                       []collector.ExcludedPVC
	ExcludedEvents                     []collector.ExcludedEvent
	ExcludedJobs                       []collector.ExcludedJob
	ExcludedCronJobs                   []collector.ExcludedCronJob
	ExcludedReplicationControllers     []collector.ExcludedReplicationController
	ExcludedIngresses                  []collector.ExcludedIngress
	ExcludedNetworkPolicies            []collector.ExcludedNetworkPolicy
	ExcludedEndpoints                  []collector.ExcludedEndpoint
	ExcludedServiceAccounts            []collector.ExcludedServiceAccount
	ExcludedLimitRanges                []collector.ExcludedLimitRange
	ExcludedResourceQuotas             []collector.ExcludedResourceQuota
	ExcludedHPAs                       []collector.ExcludedHPA
	ExcludedVPAs                       []collector.ExcludedVPA
	ExcludedRoles                      []collector.ExcludedRole
	ExcludedRoleBindings               []collector.ExcludedRoleBinding
	ExcludedClusterRoles               []string
	ExcludedClusterRoleBindings        []string
	ExcludedPDBs                       []collector.ExcludedPDB
	ExcludedPSPs                       []string
	ExcludedCRDs                       []string
	ExcludedReplicaSet                 []collector.ExcludedReplicaSet
	ExcludedStorageClasses             []string
	ExcludedPVs                        []string
	ExcludedIngressClasses             []string
	ExcludedNodes                      []string
	ExcludedCRDGroups                  []string
	WatchedCRDs                        []string
	ExcludedCSINodes                   []string
	ExcludedDatadogReplicaSets         []collector.ExcludedDatadogExtendedDaemonSetReplicaSet
	ExcludedArgoRollouts               []collector.ExcludedArgoRollout
	ExcludedKedaScaledJobs             []collector.ExcludedScaledJob
	ExcludedKedaScaledObjects          []collector.ExcludedScaledObject
	ExcludedCSIDrivers                 []string
	ExcludedCSIStorageCapacities       []collector.ExcludedCSIStorageCapacity
	ExcludedVolumeAttachments          []string
	ExcludedKubeflowNotebooks          []collector.ExcludedKubeflowNotebook
	ExcludedVolcanoJobs                []collector.ExcludedVolcanoJob
	ExcludedSparkApplications          []collector.ExcludedSparkApplication
	ExcludedScheduledSparkApplications []collector.ExcludedScheduledSparkApplication
	ExcludedCNPGClusters               []collector.ExcludedCNPGCluster
	ExcludedWorkerDeployments          []collector.ExcludedWorkerDeployment
	ExcludedCronWorkflows              []collector.ExcludedCronWorkflow
	ExcludedArgoCDApplications         []collector.ExcludedArgoCDApplication
	ExcludedArgoCDApplicationSets      []collector.ExcludedArgoCDApplicationSet
	ExcludedFlaggerCanaries            []collector.ExcludedFlaggerCanary
	ExcludedFlaggerMetricTemplates     []collector.ExcludedFlaggerMetricTemplate
	ExcludedFlaggerAlertProviders      []collector.ExcludedFlaggerAlertProvider
	ExcludedRuntimeClasses             []string

	DisabledCollectors []string

	// MigPartedConfigMapName/Namespace locate the NVIDIA mig-parted ConfigMap;
	// empty values fall back to the GPU operator defaults.
	MigPartedConfigMapName      string
	MigPartedConfigMapNamespace string

	// CustomConfigMapRules is the raw CUSTOM_CONFIGMAPS setting: which
	// ConfigMaps the user opted in to sending. Empty collects none.
	CustomConfigMapRules string

	KubeContextName         string
	DakrURL                 string
	ClusterToken            string
	DisableGPUMetrics       bool
	UpdateInterval          time.Duration
	NodeMetricsInterval     time.Duration
	ClusterSnapshotInterval time.Duration
	BufferSize              int
	MaskSecretData          bool
	// DisableEnvVarCollection removes environment variables from every object
	// before it is sent to Dakr (ENV_VAR_COLLECTION=disabled).
	DisableEnvVarCollection bool
	NumResourceProcessors   int
	NodeMetricsConcurrency  int
	NodemonRequestTimeout   time.Duration
	KubeletFallbackTimeout  time.Duration

	// SchedulerMetricsScrapeInterval bounds how often the SchedulerMetrics
	// collector scrapes dz-scheduler's /metrics endpoint. See
	// collector.DefaultSchedulerMetricsScrapeInterval's doc comment for the
	// default's reasoning.
	SchedulerMetricsScrapeInterval time.Duration

	// KEDAMetricsEndpoint is the full URL of the KEDA operator /metrics endpoint
	// scraped by the KedaScalerMetrics collector. Empty means the collector
	// applies collector.DefaultKedaMetricsEndpoint (KEDA in devzero-system).
	KEDAMetricsEndpoint string
}

// String keeps ClusterToken out of logs and telemetry: the config is dumped
// with %v/%+v on every (re)initialisation and config change.
func (c PolicyConfig) String() string {
	type plain PolicyConfig
	p := plain(c)
	if p.ClusterToken != "" {
		p.ClusterToken = "[REDACTED]"
	}
	return fmt.Sprintf("%+v", p)
}

// ========================================
// RBAC — LEAST PRIVILEGE
// ========================================
// These markers generate config/rbac/role.yaml (the kustomize/dist ClusterRole).
// The Helm chart's ClusterRole (helm-chart/zxporter/templates/zxporter-rbac.yaml)
// must grant the same rules; keep the two in step.
//
// The ClusterRole is read-only. zxporter's only writes are namespaced and named:
// its own token Secret (or ConfigMap), its leader-election Lease and Events
// (config/rbac/leader_election_role.yaml), and, when enabled, its own nodemon-gpu
// DaemonSet and its own Deployment (gpu_runtime_patcher_role.yaml, the chart's
// cluster-sizer Role). Do not add a cluster-scoped write here. Reaching nodemon
// through the API-server pod proxy is a namespaced get on pods/proxy
// (config/rbac/nodemon_proxy_role.yaml), not a ClusterRole rule.
//
// Not granted, on purpose:
//   - Secrets at cluster scope: a list verb cannot be narrowed to metadata, so
//     listing Secret metadata would expose every Secret value.
//   - Any write on Deployments, Services, ServiceAccounts, RBAC objects or
//     APIServices. Those grants served a metrics-server bootstrap that no longer
//     exists, and were removed.
//   - nodes/metrics, nodes/status, pods/status: no code reads these subresources.

// CollectionPolicy CRD: read only. Nothing in zxporter writes a CollectionPolicy
// or its status, and it sets no finalizers.
// +kubebuilder:rbac:groups=devzero.io,resources=collectionpolicies,verbs=get;list;watch

// ConfigMaps: only the three ConfigMaps collectors read, by name, never a
// cluster-wide read. kubeadm-config (kube-system, API endpoint),
// cluster-autoscaler-status (kube-system, ClusterAutoscalerStatusCollector) and
// NVIDIA mig-parted's default-mig-parted-config (MigPartedConfigCollector). The
// list/watch requests carry a metadata.name field selector, which is what lets
// RBAC authorize them against resourceNames. A ClusterRole's resourceNames match
// the name in every namespace.
// ConfigMaps a user selects with the chart value zxporter.customConfigMaps get
// roles of their own from the chart (templates/custom-configmaps-rbac.yaml).
// liqo-clusterid-configmap is Liqo's own cluster ID (ClusterCollector), read
// with a plain get, so a peered cluster can be linked to its peer.
// +kubebuilder:rbac:groups="",resources=configmaps,resourceNames=kubeadm-config;cluster-autoscaler-status;default-mig-parted-config;liqo-clusterid-configmap,verbs=get;list;watch

// nodes/proxy: kubelet Summary API fallback (/stats/summary) for nodes without a nodemon pod
// +kubebuilder:rbac:groups="",resources=nodes/proxy,verbs=get

// SchedulerMetricsCollector (issue #10055): reads the dz-scheduler Lease's holderIdentity
// to scrape the current leader pod directly instead of the Service VIP, which could
// otherwise get stuck scraping a standby replica that reports all-zero placement metrics.
// Restricted to the one named Lease dz-scheduler ships -- this collector never needs any
// other Lease in the cluster. zxporter's own leader-election Role (config/rbac/leader_election_role.yaml)
// does NOT cover this: that Role is namespaced to wherever zxporter itself is deployed,
// which is not always devzero-system (dz-scheduler's namespace) -- see
// docs/prometheus-migration-guide.md's devzero-zxporter examples.
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,resourceNames=dz-scheduler,verbs=get

// Inventory reads of objects that used to carry bootstrap writes (now removed).
// +kubebuilder:rbac:groups="",resources=serviceaccounts;services,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles;clusterrolebindings;rolebindings,verbs=get;list;watch

// Core Kubernetes resources (READ-ONLY monitoring and collection)
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=limitranges,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=resourcequotas,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=replicationcontrollers,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=endpoints,verbs=get;list;watch

// Apps API Group resources (READ-ONLY monitoring)
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=daemonsets,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=replicasets,verbs=get;list;watch

// Batch API Group resources
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch
// +kubebuilder:rbac:groups=batch,resources=cronjobs,verbs=get;list;watch

// Metrics API Group resources
// +kubebuilder:rbac:groups=metrics.k8s.io,resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=metrics.k8s.io,resources=nodes,verbs=get;list;watch

// Networking API Group resources
// +kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses,verbs=get;list;watch
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=networking.k8s.io,resources=ingressclasses,verbs=get;list;watch

// RBAC resources (READ-ONLY monitoring - note: write permissions declared above for bootstrap)
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles,verbs=get;list;watch

// Autoscaling API Group resources
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch
// +kubebuilder:rbac:groups=autoscaling.k8s.io,resources=verticalpodautoscalers,verbs=get;list;watch

// Policy API Group resources
//+kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch

// Storage API Group resources
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.k8s.io,resources=csinodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.k8s.io,resources=csidrivers,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.k8s.io,resources=csistoragecapacities,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.k8s.io,resources=volumeattachments,verbs=get;list;watch
// +kubebuilder:rbac:groups=node.k8s.io,resources=runtimeclasses,verbs=get;list;watch

// ========================================
// OPTIONAL THIRD-PARTY RESOURCES
// ========================================
// These permissions are for optional third-party operators.
// All collectors gracefully handle missing CRDs and can be disabled via DisabledCollectors config.

// Karpenter node provisioning (optional - only if Karpenter operator installed)
// +kubebuilder:rbac:groups=karpenter.sh,resources=provisioners;machines;nodepools;nodeclaims;nodeoverlays,verbs=get;list;watch
// +kubebuilder:rbac:groups=karpenter.k8s.aws,resources=awsnodetemplates;ec2nodeclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=karpenter.azure.com,resources=aksnodeclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=karpenter.k8s.oracle,resources=ocinodeclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=oci.oraclecloud.com,resources=ocinodeclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=karpenter.k8s.gcp,resources=gcenodeclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=devzero.karpenter.sh,resources=karpentersettings,verbs=get;list;watch

// API Extensions (READ-ONLY for CRD discovery)
//+kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch

// Optional third-party monitoring integrations
// +kubebuilder:rbac:groups=datadoghq.com,resources=extendeddaemonsetreplicasets,verbs=get;list;watch
// +kubebuilder:rbac:groups=argoproj.io,resources=rollouts,verbs=get;list;watch
// applications and applicationsets are Argo CD, a different project from the
// Argo Rollouts rollouts above that happens to share the argoproj.io group.
// +kubebuilder:rbac:groups=argoproj.io,resources=applications;applicationsets,verbs=get;list;watch
// +kubebuilder:rbac:groups=keda.sh,resources=scaledobjects;scaledjobs;triggerauthentications;clustertriggerauthentications,verbs=get;list;watch
// +kubebuilder:rbac:groups=kubeflow.org,resources=notebooks,verbs=get;list;watch
// +kubebuilder:rbac:groups=batch.volcano.sh,resources=jobs,verbs=get;list;watch
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=clusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=workers.cursor.com,resources=workerdeployments,verbs=get;list;watch
// +kubebuilder:rbac:groups=argoproj.io,resources=cronworkflows;workflows,verbs=get;list;watch
// +kubebuilder:rbac:groups=sparkoperator.k8s.io,resources=sparkapplications;scheduledsparkapplications,verbs=get;list;watch

// WorkloadRecommendation CRD for syncing in-cluster recommendations back to control plane
// +kubebuilder:rbac:groups=dakr.devzero.io,resources=workloadrecommendations,verbs=get;list;watch

// WorkloadRule CRD for syncing OOM events back to control plane
// +kubebuilder:rbac:groups=dakr.devzero.io,resources=workloadrules,verbs=get;list;watch
// WorkloadOptimizationPolicy CRs (cluster-scoped) reflected into the control plane
// +kubebuilder:rbac:groups=dakr.devzero.io,resources=workloadoptimizationpolicies,verbs=get;list;watch

// Kyverno admission policies and policy reports (optional - only if Kyverno installed)
// +kubebuilder:rbac:groups=kyverno.io,resources=policies;clusterpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=policies.kyverno.io,resources=validatingpolicies;namespacedvalidatingpolicies;mutatingpolicies;namespacedmutatingpolicies;imagevalidatingpolicies;namespacedimagevalidatingpolicies;generatingpolicies;namespacedgeneratingpolicies;deletingpolicies;namespaceddeletingpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=wgpolicyk8s.io,resources=policyreports;clusterpolicyreports,verbs=get;list;watch

// Gatekeeper constraint templates and dynamic constraint kinds (optional - only if Gatekeeper installed).
// Constraint kinds are generated per ConstraintTemplate, so the constraints group needs a wildcard.
// +kubebuilder:rbac:groups=templates.gatekeeper.sh,resources=constrainttemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=constraints.gatekeeper.sh,resources=*,verbs=get;list;watch
// +kubebuilder:rbac:groups=status.gatekeeper.sh,resources=*,verbs=get;list;watch

// External resource groups (optional), collected without interpreting them.
// Keep in step with externalResourceGroups in the collector package.
// +kubebuilder:rbac:groups=analysis.scaleops.sh;autoscaling.cast.ai;castware.cast.ai;live.cast.ai;perfectscale.io;pod-mutations.cast.ai;runtime.podmotion.komodor.com;sedai.dev;sedai.iac;thoras.ai,resources=*,verbs=get;list;watch
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=mutatingwebhookconfigurations;validatingwebhookconfigurations;mutatingadmissionpolicies;mutatingadmissionpolicybindings;validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=get;list;watch

// FluxCD GitOps sources, reconcilers and notification kinds (optional - only
// if Flux installed). image.toolkit.fluxcd.io is the image-reflector/
// image-automation controllers, an optional add-on even on Flux clusters.
// +kubebuilder:rbac:groups=source.toolkit.fluxcd.io,resources=gitrepositories;ocirepositories;helmrepositories;helmcharts;buckets;externalartifacts,verbs=get;list;watch
// +kubebuilder:rbac:groups=kustomize.toolkit.fluxcd.io,resources=kustomizations,verbs=get;list;watch
// +kubebuilder:rbac:groups=helm.toolkit.fluxcd.io,resources=helmreleases,verbs=get;list;watch
// +kubebuilder:rbac:groups=notification.toolkit.fluxcd.io,resources=alerts;providers;receivers,verbs=get;list;watch
// +kubebuilder:rbac:groups=fluxcd.controlplane.io,resources=fluxinstances;fluxreports;resourcesetinputproviders;resourcesets,verbs=get;list;watch
// +kubebuilder:rbac:groups=image.toolkit.fluxcd.io,resources=imagerepositories;imagepolicies;imageupdateautomations,verbs=get;list;watch

// Flagger progressive-delivery kinds (optional - only if Flagger installed).
// +kubebuilder:rbac:groups=flagger.app,resources=canaries;metrictemplates;alertproviders,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *CollectionPolicyReconciler) Reconcile(
	ctx context.Context,
	req ctrl.Request,
) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Check if TelemetryLogger is nil
	if r.TelemetryLogger == nil {
		return ctrl.Result{}, fmt.Errorf("TelemetryLogger is nil")
	}

	// Create a new config object from the policy and environment
	newEnvSpec, err := util.LoadCollectionPolicySpecFromEnv()
	if err != nil {
		r.TelemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_ERROR,
			"CollectionPolicyReconciler_Reconcile",
			"Failed to load collection policy spec from environment variables",
			err,
			map[string]string{
				"error_type":       "env_config_load_failed",
				"zxporter_version": version.Get().String(),
			},
		)
		logger.Error(err, "Error loading ENV variables")
	}

	// Create a new config object from the policy and environment
	newConfig, configChanged := r.createNewConfig(&newEnvSpec, logger)

	// Check if we need to restart collectors due to config change
	if configChanged && r.IsRunning {
		r.TelemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_INFO,
			"CollectionPolicyReconciler_Reconcile",
			"Configuration changed, restarting collectors",
			nil,
			map[string]string{
				"config_changed":   fmt.Sprintf("%t", configChanged),
				"zxporter_version": version.Get().String(),
			},
		)
		logger.Info("Configuration changed, restarting collectors")
		return r.restartCollectors(ctx, newConfig)
	}

	// Initialize collection system if not already running
	if !r.IsRunning {
		logger.Info("Collection system not running, initializing")
		return r.initializeCollectors(ctx, newConfig)
	}

	// Retry any collectors that were unavailable at startup (e.g., CRDs installed after zxporter)
	r.retryPendingCollectors(ctx)

	return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
}

// retryPendingCollectors registers and starts collectors that could not run earlier:
// CRD-based collectors whose CRD was absent at startup (e.g. KEDA installed after
// zxporter), and collectors whose Start failed on a restart or re-enable path (see
// requeueFailedStart). An entry stays pending until its collector is running, so one
// failed Start is retried on the next reconcile rather than disabling the collector
// until the pod restarts.
func (r *CollectionPolicyReconciler) retryPendingCollectors(ctx context.Context) {
	r.pendingMu.Lock()
	defer r.pendingMu.Unlock()

	if len(r.pendingCollectors) == 0 {
		return
	}

	logger := r.Log.WithName("retry-pending")
	var stillPending []pendingCollector

	for _, pc := range r.pendingCollectors {
		if r.CurrentConfig != nil && slices.Contains(r.CurrentConfig.DisabledCollectors, pc.name.String()) {
			logger.Info("Pending collector has since been disabled, dropping it", "type", pc.name.String())
			continue
		}
		newCollector := pc.factory()
		if newCollector == nil {
			logger.Info("No collector can be built for pending type, dropping it", "type", pc.name.String())
			continue
		}
		if !newCollector.IsAvailable(ctx) {
			stillPending = append(stillPending, pc)
			continue
		}

		// RegisterCollector keys the collector by its GetType(), so every lookup below
		// uses that same key. Starting by pc.name used to fail as "not registered" for any
		// collector whose GetType() differed from its ResourceType name (the KEDA
		// ScaledJob/ScaledObject collectors did), and that failure path leaked the
		// manager mutex. TestResourceCollectorSpecs_TypeMatchesName pins the two equal.
		key := newCollector.GetType()
		if r.CollectionManager.IsCollectorRunning(key) {
			logger.Info("Pending collector is already running, dropping it", "type", key)
			continue
		}
		if r.CollectionManager.GetCollector(key) != nil {
			// A registered instance that is not running is one whose Start failed. It
			// would refuse this fresh instance as "already registered"; replace it.
			_ = r.CollectionManager.DeregisterCollector(key)
		}

		logger.Info("Previously unavailable collector is now available, registering", "type", key)
		if err := r.CollectionManager.RegisterCollector(newCollector); err != nil {
			logger.Error(err, "Failed to register collector", "type", key)
			stillPending = append(stillPending, pc)
			continue
		}
		if err := r.CollectionManager.StartCollector(ctx, key); err != nil {
			logger.Error(err, "Failed to start collector, will retry", "type", key)
			// Deregister the failed instance so the next attempt can register a fresh
			// one, and keep the entry: dropping it made one transient failure permanent.
			_ = r.CollectionManager.DeregisterCollector(key)
			stillPending = append(stillPending, pc)
			continue
		}
		r.rewireCollector(key)
		logger.Info("Successfully started previously unavailable collector", "type", key)
	}

	r.pendingCollectors = stillPending
}

// requeueFailedStart handles a collector that registered but failed to Start on the
// restart or re-enable path: it deregisters the failed instance (which would otherwise
// refuse any replacement as "already registered") and queues the type for
// retryPendingCollectors, which rebuilds it from the configuration current at retry time.
func (r *CollectionPolicyReconciler) requeueFailedStart(
	logger logr.Logger,
	registeredKey string,
	collectorType string,
	metricsClient *metricsv1.Clientset,
) {
	_ = r.CollectionManager.DeregisterCollector(registeredKey)

	var resourceType collector.ResourceType
	found := false
	for _, rt := range collector.AllResourceTypes() {
		if rt.String() == collectorType {
			resourceType, found = rt, true
			break
		}
	}
	if !found {
		logger.Info("No resource type for failed collector, it will not be retried", "type", collectorType)
		return
	}

	r.pendingMu.Lock()
	defer r.pendingMu.Unlock()
	for _, pc := range r.pendingCollectors {
		if pc.name == resourceType {
			return
		}
	}
	r.pendingCollectors = append(r.pendingCollectors, pendingCollector{
		name: resourceType,
		factory: func() collector.ResourceCollector {
			return r.buildCollectorFromSpecs(logger, resourceType, metricsClient)
		},
	})
	logger.Info("Queued collector for retry after a failed start", "type", collectorType)
}

// buildCollectorFromSpecs builds a fresh collector of the given type from the current
// configuration, or returns nil when registerResourceCollectors does not manage that type.
func (r *CollectionPolicyReconciler) buildCollectorFromSpecs(
	logger logr.Logger,
	resourceType collector.ResourceType,
	metricsClient *metricsv1.Clientset,
) collector.ResourceCollector {
	config := r.CurrentConfig
	if config == nil {
		config = &PolicyConfig{}
	}
	for _, spec := range r.resourceCollectorSpecs(logger, config, metricsClient) {
		if spec.name != resourceType {
			continue
		}
		if spec.factory != nil {
			return spec.factory()
		}
		return spec.collector
	}
	return nil
}

// rewireCollector restores the cross-collector wiring a freshly started collector of this
// type needs. A replacement is a new object and has lost whatever was set on the old one.
func (r *CollectionPolicyReconciler) rewireCollector(collectorType string) {
	switch collectorType {
	case collector.Pod.String():
		r.wireMpaPublisherIntoPodCollector()
		r.wireOOMReconcilerIntoPodCollector()
	case collector.Event.String():
		// The PDB / node / Karpenter collectors need no equivalent handling: the
		// EventCollector resolves those through the CollectionManager on every event, so
		// replacing one of them is picked up without re-wiring.
		r.wireDisruptionSourcesIntoEventCollector()
		r.wireOOMReconcilerIntoEventCollector()
	case collector.Node.String():
		r.wireNodeClaimSourceIntoNodeCollector()
	}
}

// createNewConfig creates a new config by merging policy and environment variables
//
//nolint:gocyclo
func (r *CollectionPolicyReconciler) createNewConfig(
	envSpec *monitoringv1.CollectionPolicySpec,
	logger logr.Logger,
) (*PolicyConfig, bool) {
	// Convert the merged spec to the PolicyConfig format
	newConfig := &PolicyConfig{
		// Target and exclusion basics
		TargetNamespaces:   envSpec.TargetSelector.Namespaces,
		ExcludedNamespaces: envSpec.Exclusions.ExcludedNamespaces,
		ExcludedNodes:      envSpec.Exclusions.ExcludedNodes,
		ExcludedCSINodes:   envSpec.Exclusions.ExcludedNodes, // Same as nodes

		// Policies
		KubeContextName:         envSpec.Policies.KubeContextName,
		DakrURL:                 envSpec.Policies.DakrURL,
		ClusterToken:            envSpec.Policies.ClusterToken,
		DisableGPUMetrics:       envSpec.Policies.DisableGPUMetrics,
		MaskSecretData:          envSpec.Policies.MaskSecretData,
		DisableEnvVarCollection: envVarCollectionDisabled(envSpec.Policies.EnvVarCollection),
		DisabledCollectors:      collector.CanonicalCollectorTypes(envSpec.Policies.DisabledCollectors),
		BufferSize:              envSpec.Policies.BufferSize,

		MigPartedConfigMapName:      envSpec.Policies.MigPartedConfigMapName,
		MigPartedConfigMapNamespace: envSpec.Policies.MigPartedConfigMapNamespace,

		CustomConfigMapRules: util.CustomConfigMapRules(),
	}

	if envSpec.Policies.NumResourceProcessors != nil &&
		*envSpec.Policies.NumResourceProcessors > 0 {
		newConfig.NumResourceProcessors = *envSpec.Policies.NumResourceProcessors
	} else {
		newConfig.NumResourceProcessors = 16
	}

	if len(newConfig.DisabledCollectors) > 0 {
		logger.Info("Disabled collectors", "name", newConfig.DisabledCollectors)
	}

	// Parse and set frequency
	frequencyStr := envSpec.Policies.Frequency
	if frequencyStr != "" {
		if freq, err := time.ParseDuration(frequencyStr); err == nil {
			newConfig.UpdateInterval = freq
		} else {
			logger.Error(err, "Error parsing frequency string", "frequency", frequencyStr)
			newConfig.UpdateInterval = 10 * time.Second // Default
		}
	} else {
		newConfig.UpdateInterval = 10 * time.Second // Default
	}

	// Set node metrics interval (6x regular interval but minimum 60s)
	nodeMetricsIntervalStr := envSpec.Policies.NodeMetricsInterval
	if nodeMetricsIntervalStr != "" {
		if interval, err := time.ParseDuration(nodeMetricsIntervalStr); err == nil {
			newConfig.NodeMetricsInterval = interval
		} else {
			logger.Error(err, "Error parsing node metrics interval", "interval", nodeMetricsIntervalStr)
			newConfig.NodeMetricsInterval = max(newConfig.UpdateInterval*6, 60*time.Second)
		}
	} else {
		newConfig.NodeMetricsInterval = max(newConfig.UpdateInterval*6, 60*time.Second)
	}

	// Bound how many nodes' metrics NodeCollector fetches in parallel per
	// sweep. See Policies.NodeMetricsConcurrency's doc comment for the
	// reasoning behind the default.
	nodeMetricsConcurrencyStr := envSpec.Policies.NodeMetricsConcurrency
	if nodeMetricsConcurrencyStr != "" {
		if concurrency, err := strconv.Atoi(nodeMetricsConcurrencyStr); err == nil && concurrency > 0 {
			newConfig.NodeMetricsConcurrency = concurrency
		} else {
			logger.Error(err, "Error parsing node metrics concurrency", "concurrency", nodeMetricsConcurrencyStr)
			newConfig.NodeMetricsConcurrency = 20 // Default
		}
	} else {
		newConfig.NodeMetricsConcurrency = 20 // Default
	}

	// Bound each HTTP call from the controller to a node's nodemon pod.
	nodemonRequestTimeoutStr := envSpec.Policies.NodemonRequestTimeout
	if nodemonRequestTimeoutStr != "" {
		if timeout, err := time.ParseDuration(nodemonRequestTimeoutStr); err == nil && timeout > 0 {
			newConfig.NodemonRequestTimeout = timeout
		} else {
			logger.Error(err, "Error parsing nodemon request timeout", "timeout", nodemonRequestTimeoutStr)
			newConfig.NodemonRequestTimeout = 15 * time.Second // Default
		}
	} else {
		newConfig.NodemonRequestTimeout = 15 * time.Second // Default
	}

	// Bound each call to the kubelet Summary API fallback. This call had no
	// timeout at all before this field was introduced.
	kubeletFallbackTimeoutStr := envSpec.Policies.KubeletFallbackTimeout
	if kubeletFallbackTimeoutStr != "" {
		if timeout, err := time.ParseDuration(kubeletFallbackTimeoutStr); err == nil && timeout > 0 {
			newConfig.KubeletFallbackTimeout = timeout
		} else {
			logger.Error(err, "Error parsing kubelet fallback timeout", "timeout", kubeletFallbackTimeoutStr)
			newConfig.KubeletFallbackTimeout = 15 * time.Second // Default
		}
	} else {
		newConfig.KubeletFallbackTimeout = 15 * time.Second // Default
	}

	// Bound how often the SchedulerMetrics collector scrapes dz-scheduler's
	// /metrics endpoint.
	schedulerMetricsScrapeIntervalStr := envSpec.Policies.SchedulerMetricsScrapeInterval
	if schedulerMetricsScrapeIntervalStr != "" {
		if interval, err := time.ParseDuration(schedulerMetricsScrapeIntervalStr); err == nil && interval > 0 {
			newConfig.SchedulerMetricsScrapeInterval = interval
		} else {
			logger.Error(err, "Error parsing scheduler metrics scrape interval", "interval", schedulerMetricsScrapeIntervalStr)
			newConfig.SchedulerMetricsScrapeInterval = collector.DefaultSchedulerMetricsScrapeInterval
		}
	} else {
		newConfig.SchedulerMetricsScrapeInterval = collector.DefaultSchedulerMetricsScrapeInterval
	}

	// KEDA operator /metrics endpoint for the KedaScalerMetrics collector.
	// Passed through verbatim; empty lets the collector apply its default
	// (collector.DefaultKedaMetricsEndpoint, KEDA in devzero-system).
	newConfig.KEDAMetricsEndpoint = envSpec.Policies.KEDAMetricsEndpoint

	// Set cluster snapshot interval (defaults to 3h for reduced network usage)
	clusterSnapshotIntervalStr := envSpec.Policies.ClusterSnapshotInterval
	if clusterSnapshotIntervalStr != "" {
		if interval, err := time.ParseDuration(clusterSnapshotIntervalStr); err == nil {
			newConfig.ClusterSnapshotInterval = interval
		} else {
			logger.Error(err, "Error parsing cluster snapshot interval", "interval", clusterSnapshotIntervalStr)
			newConfig.ClusterSnapshotInterval = 3 * time.Hour // Default to 3 hours
		}
	} else {
		newConfig.ClusterSnapshotInterval = 3 * time.Hour // Default to 3 hours
	}

	// Convert all excluded resources
	// Pods
	for _, pod := range envSpec.Exclusions.ExcludedPods {
		newConfig.ExcludedPods = append(newConfig.ExcludedPods, collector.ExcludedPod{
			Namespace: pod.Namespace,
			Name:      pod.Name,
		})
	}

	// Deployments
	for _, deploy := range envSpec.Exclusions.ExcludedDeployments {
		newConfig.ExcludedDeployments = append(
			newConfig.ExcludedDeployments,
			collector.ExcludedDeployment{
				Namespace: deploy.Namespace,
				Name:      deploy.Name,
			},
		)
	}

	// StatefulSets
	for _, sts := range envSpec.Exclusions.ExcludedStatefulSets {
		newConfig.ExcludedStatefulSets = append(
			newConfig.ExcludedStatefulSets,
			collector.ExcludedStatefulSet{
				Namespace: sts.Namespace,
				Name:      sts.Name,
			},
		)
	}

	// DaemonSets
	for _, ds := range envSpec.Exclusions.ExcludedDaemonSets {
		newConfig.ExcludedDaemonSets = append(
			newConfig.ExcludedDaemonSets,
			collector.ExcludedDaemonSet{
				Namespace: ds.Namespace,
				Name:      ds.Name,
			},
		)
	}

	// Services
	for _, svc := range envSpec.Exclusions.ExcludedServices {
		newConfig.ExcludedServices = append(newConfig.ExcludedServices, collector.ExcludedService{
			Namespace: svc.Namespace,
			Name:      svc.Name,
		})
	}

	// PVCs
	for _, pvc := range envSpec.Exclusions.ExcludedPVCs {
		newConfig.ExcludedPVCs = append(newConfig.ExcludedPVCs, collector.ExcludedPVC{
			Namespace: pvc.Namespace,
			Name:      pvc.Name,
		})
	}

	// Jobs
	for _, job := range envSpec.Exclusions.ExcludedJobs {
		newConfig.ExcludedJobs = append(newConfig.ExcludedJobs, collector.ExcludedJob{
			Namespace: job.Namespace,
			Name:      job.Name,
		})
	}

	// CronJobs
	for _, cron := range envSpec.Exclusions.ExcludedCronJobs {
		newConfig.ExcludedCronJobs = append(newConfig.ExcludedCronJobs, collector.ExcludedCronJob{
			Namespace: cron.Namespace,
			Name:      cron.Name,
		})
	}

	// ReplicationControllers
	for _, rc := range envSpec.Exclusions.ExcludedReplicationControllers {
		newConfig.ExcludedReplicationControllers = append(
			newConfig.ExcludedReplicationControllers,
			collector.ExcludedReplicationController{
				Namespace: rc.Namespace,
				Name:      rc.Name,
			},
		)
	}

	// Ingresses
	for _, ing := range envSpec.Exclusions.ExcludedIngresses {
		newConfig.ExcludedIngresses = append(newConfig.ExcludedIngresses, collector.ExcludedIngress{
			Namespace: ing.Namespace,
			Name:      ing.Name,
		})
	}

	// IngressClasses
	newConfig.ExcludedIngressClasses = envSpec.Exclusions.ExcludedIngressClasses

	// NetworkPolicies
	for _, netpol := range envSpec.Exclusions.ExcludedNetworkPolicies {
		newConfig.ExcludedNetworkPolicies = append(
			newConfig.ExcludedNetworkPolicies,
			collector.ExcludedNetworkPolicy{
				Namespace: netpol.Namespace,
				Name:      netpol.Name,
			},
		)
	}

	// Endpoints
	for _, ep := range envSpec.Exclusions.ExcludedEndpoints {
		newConfig.ExcludedEndpoints = append(
			newConfig.ExcludedEndpoints,
			collector.ExcludedEndpoint{
				Namespace: ep.Namespace,
				Name:      ep.Name,
			},
		)
	}

	// ServiceAccounts
	for _, sa := range envSpec.Exclusions.ExcludedServiceAccounts {
		newConfig.ExcludedServiceAccounts = append(
			newConfig.ExcludedServiceAccounts,
			collector.ExcludedServiceAccount{
				Namespace: sa.Namespace,
				Name:      sa.Name,
			},
		)
	}

	// LimitRanges
	for _, lr := range envSpec.Exclusions.ExcludedLimitRanges {
		newConfig.ExcludedLimitRanges = append(
			newConfig.ExcludedLimitRanges,
			collector.ExcludedLimitRange{
				Namespace: lr.Namespace,
				Name:      lr.Name,
			},
		)
	}

	// ResourceQuotas
	for _, rq := range envSpec.Exclusions.ExcludedResourceQuotas {
		newConfig.ExcludedResourceQuotas = append(
			newConfig.ExcludedResourceQuotas,
			collector.ExcludedResourceQuota{
				Namespace: rq.Namespace,
				Name:      rq.Name,
			},
		)
	}

	// HPAs
	for _, hpa := range envSpec.Exclusions.ExcludedHPAs {
		newConfig.ExcludedHPAs = append(newConfig.ExcludedHPAs, collector.ExcludedHPA{
			Namespace: hpa.Namespace,
			Name:      hpa.Name,
		})
	}

	// VPAs
	for _, vpa := range envSpec.Exclusions.ExcludedVPAs {
		newConfig.ExcludedVPAs = append(newConfig.ExcludedVPAs, collector.ExcludedVPA{
			Namespace: vpa.Namespace,
			Name:      vpa.Name,
		})
	}

	// Roles
	for _, role := range envSpec.Exclusions.ExcludedRoles {
		newConfig.ExcludedRoles = append(newConfig.ExcludedRoles, collector.ExcludedRole{
			Namespace: role.Namespace,
			Name:      role.Name,
		})
	}

	// RoleBindings
	for _, rb := range envSpec.Exclusions.ExcludedRoleBindings {
		newConfig.ExcludedRoleBindings = append(
			newConfig.ExcludedRoleBindings,
			collector.ExcludedRoleBinding{
				Namespace: rb.Namespace,
				Name:      rb.Name,
			},
		)
	}

	// ClusterRoles
	newConfig.ExcludedClusterRoles = envSpec.Exclusions.ExcludedClusterRoles

	// ClusterRoleBindings
	newConfig.ExcludedClusterRoleBindings = envSpec.Exclusions.ExcludedClusterRoleBindings

	// PDBs
	for _, pdb := range envSpec.Exclusions.ExcludedPDBs {
		newConfig.ExcludedPDBs = append(newConfig.ExcludedPDBs, collector.ExcludedPDB{
			Namespace: pdb.Namespace,
			Name:      pdb.Name,
		})
	}

	// PSPs
	newConfig.ExcludedPSPs = envSpec.Exclusions.ExcludedPSPs

	// PVs
	newConfig.ExcludedPVs = envSpec.Exclusions.ExcludedPVs

	// StorageClasses
	newConfig.ExcludedStorageClasses = envSpec.Exclusions.ExcludedStorageClasses

	// CRDs
	newConfig.ExcludedCRDs = envSpec.Exclusions.ExcludedCRDs

	// CRDGroups
	newConfig.ExcludedCRDGroups = envSpec.Exclusions.ExcludedCRDGroups

	// KEDA ScaledJob
	for _, scaledJob := range envSpec.Exclusions.ExcludedScaledJobs {
		newConfig.ExcludedKedaScaledJobs = append(
			newConfig.ExcludedKedaScaledJobs,
			collector.ExcludedScaledJob{
				Namespace: scaledJob.Namespace,
				Name:      scaledJob.Name,
			},
		)
	}

	// KEDA ScaledObject
	for _, scaledObject := range envSpec.Exclusions.ExcludedScaledObjects {
		newConfig.ExcludedKedaScaledObjects = append(
			newConfig.ExcludedKedaScaledObjects,
			collector.ExcludedScaledObject{
				Namespace: scaledObject.Namespace,
				Name:      scaledObject.Name,
			},
		)
	}

	// CSI
	newConfig.ExcludedCSIDrivers = envSpec.Exclusions.ExcludedCSIDrivers
	for _, csc := range envSpec.Exclusions.ExcludedCSIStorageCapacities {
		newConfig.ExcludedCSIStorageCapacities = append(
			newConfig.ExcludedCSIStorageCapacities,
			collector.ExcludedCSIStorageCapacity{
				Namespace: csc.Namespace,
				Name:      csc.Name,
			},
		)
	}
	newConfig.ExcludedVolumeAttachments = envSpec.Exclusions.ExcludedVolumeAttachments

	// Kubeflow Notebooks
	for _, notebook := range envSpec.Exclusions.ExcludedKubeflowNotebooks {
		newConfig.ExcludedKubeflowNotebooks = append(
			newConfig.ExcludedKubeflowNotebooks,
			collector.ExcludedKubeflowNotebook{
				Namespace: notebook.Namespace,
				Name:      notebook.Name,
			},
		)
	}

	// Volcano Jobs
	for _, job := range envSpec.Exclusions.ExcludedVolcanoJobs {
		newConfig.ExcludedVolcanoJobs = append(
			newConfig.ExcludedVolcanoJobs,
			collector.ExcludedVolcanoJob{
				Namespace: job.Namespace,
				Name:      job.Name,
			},
		)
	}

	// Spark Applications
	for _, app := range envSpec.Exclusions.ExcludedSparkApplications {
		newConfig.ExcludedSparkApplications = append(
			newConfig.ExcludedSparkApplications,
			collector.ExcludedSparkApplication{
				Namespace: app.Namespace,
				Name:      app.Name,
			},
		)
	}

	// Scheduled Spark Applications
	for _, app := range envSpec.Exclusions.ExcludedScheduledSparkApplications {
		newConfig.ExcludedScheduledSparkApplications = append(
			newConfig.ExcludedScheduledSparkApplications,
			collector.ExcludedScheduledSparkApplication{
				Namespace: app.Namespace,
				Name:      app.Name,
			},
		)
	}

	// CloudNativePG Clusters
	for _, cluster := range envSpec.Exclusions.ExcludedCNPGClusters {
		newConfig.ExcludedCNPGClusters = append(newConfig.ExcludedCNPGClusters, collector.ExcludedCNPGCluster{
			Namespace: cluster.Namespace,
			Name:      cluster.Name,
		})
	}

	// Cursor WorkerDeployments
	for _, wd := range envSpec.Exclusions.ExcludedWorkerDeployments {
		newConfig.ExcludedWorkerDeployments = append(newConfig.ExcludedWorkerDeployments, collector.ExcludedWorkerDeployment{
			Namespace: wd.Namespace,
			Name:      wd.Name,
		})
	}

	// Argo CronWorkflows
	for _, cw := range envSpec.Exclusions.ExcludedCronWorkflows {
		newConfig.ExcludedCronWorkflows = append(newConfig.ExcludedCronWorkflows, collector.ExcludedCronWorkflow{
			Namespace: cw.Namespace,
			Name:      cw.Name,
		})
	}

	// Argo CD Applications
	for _, app := range envSpec.Exclusions.ExcludedArgoCDApplications {
		newConfig.ExcludedArgoCDApplications = append(
			newConfig.ExcludedArgoCDApplications,
			collector.ExcludedArgoCDApplication{
				Namespace: app.Namespace,
				Name:      app.Name,
			},
		)
	}

	// Argo CD ApplicationSets
	for _, appSet := range envSpec.Exclusions.ExcludedArgoCDApplicationSets {
		newConfig.ExcludedArgoCDApplicationSets = append(
			newConfig.ExcludedArgoCDApplicationSets,
			collector.ExcludedArgoCDApplicationSet{
				Namespace: appSet.Namespace,
				Name:      appSet.Name,
			},
		)
	}

	// Flagger Canaries
	for _, canary := range envSpec.Exclusions.ExcludedFlaggerCanaries {
		newConfig.ExcludedFlaggerCanaries = append(
			newConfig.ExcludedFlaggerCanaries,
			collector.ExcludedFlaggerCanary{
				Namespace: canary.Namespace,
				Name:      canary.Name,
			},
		)
	}

	// Flagger MetricTemplates
	for _, template := range envSpec.Exclusions.ExcludedFlaggerMetricTemplates {
		newConfig.ExcludedFlaggerMetricTemplates = append(
			newConfig.ExcludedFlaggerMetricTemplates,
			collector.ExcludedFlaggerMetricTemplate{
				Namespace: template.Namespace,
				Name:      template.Name,
			},
		)
	}

	// Flagger AlertProviders
	for _, provider := range envSpec.Exclusions.ExcludedFlaggerAlertProviders {
		newConfig.ExcludedFlaggerAlertProviders = append(
			newConfig.ExcludedFlaggerAlertProviders,
			collector.ExcludedFlaggerAlertProvider{
				Namespace: provider.Namespace,
				Name:      provider.Name,
			},
		)
	}

	// Events - these are special with more fields
	for _, event := range envSpec.Exclusions.ExcludedEvents {
		newConfig.ExcludedEvents = append(newConfig.ExcludedEvents, collector.ExcludedEvent{
			Namespace: event.Namespace,
			Name:      event.Name,
		})
	}

	// RuntimeClasses - cluster-scoped, names only
	newConfig.ExcludedRuntimeClasses = envSpec.Exclusions.ExcludedRuntimeClasses

	// Watched CRDs
	newConfig.WatchedCRDs = envSpec.Policies.WatchedCRDs

	// Check if config has changed
	configChanged := false
	if r.CurrentConfig == nil {
		configChanged = true
	} else {
		configChanged = !reflect.DeepEqual(r.CurrentConfig, newConfig)

		if configChanged {
			logger.Info("Configuration changed",
				"old", fmt.Sprintf("%+v", r.CurrentConfig),
				"new", fmt.Sprintf("%+v", newConfig))
		}
	}

	return newConfig, configChanged
}

// identifyAffectedCollectors determines which collectors are affected by configuration changes
//
//nolint:gocyclo
func (r *CollectionPolicyReconciler) identifyAffectedCollectors(
	oldConfig, newConfig *PolicyConfig,
) map[string]bool {
	affectedCollectors := make(map[string]bool)

	// Check namespaces and general settings that affect all collectors
	if !reflect.DeepEqual(oldConfig.TargetNamespaces, newConfig.TargetNamespaces) ||
		!reflect.DeepEqual(oldConfig.ExcludedNamespaces, newConfig.ExcludedNamespaces) ||
		oldConfig.BufferSize != newConfig.BufferSize {
		// These changes affect all collectors, return empty map to signal full restart
		return nil
	}

	// Check exclusion lists that affect specific collectors
	if !reflect.DeepEqual(oldConfig.ExcludedPods, newConfig.ExcludedPods) {
		affectedCollectors["pod"] = true
		affectedCollectors["container_resource"] = true
	}

	if !reflect.DeepEqual(
		oldConfig.ExcludedDeployments,
		newConfig.ExcludedDeployments,
	) { // TODO: should depployment influence container and pod collectors?
		affectedCollectors["deployment"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedStatefulSets, newConfig.ExcludedStatefulSets) {
		affectedCollectors["stateful_set"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedReplicaSet, newConfig.ExcludedReplicaSet) {
		affectedCollectors["replica_set"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedDaemonSets, newConfig.ExcludedDaemonSets) {
		affectedCollectors["daemon_set"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedServices, newConfig.ExcludedServices) {
		affectedCollectors["service"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedPVCs, newConfig.ExcludedPVCs) {
		affectedCollectors["persistent_volume_claim"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedEvents, newConfig.ExcludedEvents) {
		affectedCollectors["event"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedJobs, newConfig.ExcludedJobs) {
		affectedCollectors["job"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedCronJobs, newConfig.ExcludedCronJobs) {
		affectedCollectors["cron_job"] = true
	}

	if !reflect.DeepEqual(
		oldConfig.ExcludedReplicationControllers,
		newConfig.ExcludedReplicationControllers,
	) {
		affectedCollectors["replication_controller"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedIngresses, newConfig.ExcludedIngresses) {
		affectedCollectors["ingress"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedNetworkPolicies, newConfig.ExcludedNetworkPolicies) {
		affectedCollectors["network_policy"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedEndpoints, newConfig.ExcludedEndpoints) {
		affectedCollectors["endpoints"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedServiceAccounts, newConfig.ExcludedServiceAccounts) {
		affectedCollectors["service_account"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedLimitRanges, newConfig.ExcludedLimitRanges) {
		affectedCollectors["limit_range"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedResourceQuotas, newConfig.ExcludedResourceQuotas) {
		affectedCollectors["resource_quota"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedHPAs, newConfig.ExcludedHPAs) {
		affectedCollectors["horizontal_pod_autoscaler"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedVPAs, newConfig.ExcludedVPAs) {
		affectedCollectors["vertical_pod_autoscaler"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedRoles, newConfig.ExcludedRoles) {
		affectedCollectors["role"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedRoleBindings, newConfig.ExcludedRoleBindings) {
		affectedCollectors["role_binding"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedClusterRoles, newConfig.ExcludedClusterRoles) {
		affectedCollectors["cluster_role"] = true
	}

	if !reflect.DeepEqual(
		oldConfig.ExcludedClusterRoleBindings,
		newConfig.ExcludedClusterRoleBindings,
	) {
		affectedCollectors["cluster_role_binding"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedPDBs, newConfig.ExcludedPDBs) {
		affectedCollectors["pod_disruption_budget"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedStorageClasses, newConfig.ExcludedStorageClasses) {
		affectedCollectors["storage_class"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedPVs, newConfig.ExcludedPVs) {
		affectedCollectors["persistent_volume"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedIngressClasses, newConfig.ExcludedIngressClasses) {
		affectedCollectors["ingress_class"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedNodes, newConfig.ExcludedNodes) {
		affectedCollectors["node"] = true
		affectedCollectors["node_resource"] = true
	}

	if oldConfig.NodeMetricsInterval != newConfig.NodeMetricsInterval {
		affectedCollectors["node_resource"] = true
	}

	if oldConfig.ClusterSnapshotInterval != newConfig.ClusterSnapshotInterval {
		affectedCollectors["cluster_snapshot"] = true
	}

	if oldConfig.SchedulerMetricsScrapeInterval != newConfig.SchedulerMetricsScrapeInterval {
		affectedCollectors["scheduler_placement_metric"] = true
	}

	if oldConfig.KEDAMetricsEndpoint != newConfig.KEDAMetricsEndpoint {
		affectedCollectors[collector.KedaScalerMetrics.String()] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedCSINodes, newConfig.ExcludedCSINodes) {
		affectedCollectors["csi_node"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedKedaScaledJobs, newConfig.ExcludedKedaScaledJobs) {
		affectedCollectors["keda_scaled_job"] = true
	}

	if !reflect.DeepEqual(
		oldConfig.ExcludedKedaScaledObjects,
		newConfig.ExcludedKedaScaledObjects,
	) {
		affectedCollectors["keda_scaled_object"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedCSIDrivers, newConfig.ExcludedCSIDrivers) {
		affectedCollectors["csi_driver"] = true
	}

	if !reflect.DeepEqual(
		oldConfig.ExcludedCSIStorageCapacities,
		newConfig.ExcludedCSIStorageCapacities,
	) {
		affectedCollectors["csi_storage_capacity"] = true
	}

	if !reflect.DeepEqual(
		oldConfig.ExcludedVolumeAttachments,
		newConfig.ExcludedVolumeAttachments,
	) {
		affectedCollectors["volume_attachment"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedRuntimeClasses, newConfig.ExcludedRuntimeClasses) {
		affectedCollectors["runtime_class"] = true
	}

	if !reflect.DeepEqual(
		oldConfig.ExcludedKubeflowNotebooks,
		newConfig.ExcludedKubeflowNotebooks,
	) {
		affectedCollectors["kubeflow_notebook"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedVolcanoJobs, newConfig.ExcludedVolcanoJobs) {
		affectedCollectors["volcano_job"] = true
	}

	if !reflect.DeepEqual(
		oldConfig.ExcludedSparkApplications,
		newConfig.ExcludedSparkApplications,
	) {
		affectedCollectors["spark_application"] = true
	}

	if !reflect.DeepEqual(
		oldConfig.ExcludedScheduledSparkApplications,
		newConfig.ExcludedScheduledSparkApplications,
	) {
		affectedCollectors["scheduled_spark_application"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedCNPGClusters, newConfig.ExcludedCNPGClusters) {
		affectedCollectors["cnpg_cluster"] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedWorkerDeployments, newConfig.ExcludedWorkerDeployments) {
		affectedCollectors[collector.WorkerDeployment.String()] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedCronWorkflows, newConfig.ExcludedCronWorkflows) {
		affectedCollectors[collector.CronWorkflow.String()] = true
		affectedCollectors[collector.ArgoWorkflow.String()] = true
	}

	if !reflect.DeepEqual(
		oldConfig.ExcludedArgoCDApplications,
		newConfig.ExcludedArgoCDApplications,
	) {
		affectedCollectors[collector.ArgoCDApplication.String()] = true
	}

	if !reflect.DeepEqual(
		oldConfig.ExcludedArgoCDApplicationSets,
		newConfig.ExcludedArgoCDApplicationSets,
	) {
		affectedCollectors[collector.ArgoCDApplicationSet.String()] = true
	}

	if !reflect.DeepEqual(oldConfig.ExcludedFlaggerCanaries, newConfig.ExcludedFlaggerCanaries) {
		affectedCollectors[collector.FlaggerCanary.String()] = true
	}

	if !reflect.DeepEqual(
		oldConfig.ExcludedFlaggerMetricTemplates,
		newConfig.ExcludedFlaggerMetricTemplates,
	) {
		affectedCollectors[collector.FlaggerMetricTemplate.String()] = true
	}

	if !reflect.DeepEqual(
		oldConfig.ExcludedFlaggerAlertProviders,
		newConfig.ExcludedFlaggerAlertProviders,
	) {
		affectedCollectors[collector.FlaggerAlertProvider.String()] = true
	}

	if oldConfig.CustomConfigMapRules != newConfig.CustomConfigMapRules {
		affectedCollectors[collector.CustomConfigMap.String()] = true
	}

	// Switching env var collection must resend every object in its new form:
	// dakr keeps the last copy it received, and an unchanged object is not sent
	// again until it changes. A full restart re-lists every informer.
	if oldConfig.DisableEnvVarCollection != newConfig.DisableEnvVarCollection {
		return nil
	}

	// Check if the special node collectors are affected by the update interval change
	if oldConfig.UpdateInterval != newConfig.UpdateInterval ||
		oldConfig.DisableGPUMetrics != newConfig.DisableGPUMetrics {
		affectedCollectors["node"] = true
		affectedCollectors["container_resource"] = true
	}

	// Add check for CRD changes
	if !reflect.DeepEqual(oldConfig.ExcludedCRDs, newConfig.ExcludedCRDs) ||
		!reflect.DeepEqual(oldConfig.ExcludedCRDGroups, newConfig.ExcludedCRDGroups) ||
		!reflect.DeepEqual(oldConfig.WatchedCRDs, newConfig.WatchedCRDs) {
		affectedCollectors["custom_resource_definition"] = true
	}

	return affectedCollectors
}

// restartCollectors stops existing collectors and starts new ones with updated config
//
//nolint:gocyclo
func (r *CollectionPolicyReconciler) restartCollectors(
	ctx context.Context,
	newConfig *PolicyConfig,
) (ctrl.Result, error) {
	if r.RestartInProgress {
		// Avoid concurrent restarts
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	r.RestartInProgress = true
	logger := r.Log.WithName("restart")

	defer func() {
		r.RestartInProgress = false
	}()

	// Check if the DisabledCollectors list has changed
	if !reflect.DeepEqual(r.CurrentConfig.DisabledCollectors, newConfig.DisabledCollectors) {
		logger.Info("Disabled collectors configuration changed, updating affected collectors")
		if err := r.handleDisabledCollectorsChange(ctx, logger, r.CurrentConfig, newConfig); err != nil {
			logger.Error(err, "Error handling disabled collectors change")
			r.TelemetryLogger.Report(
				gen.LogLevel_LOG_LEVEL_ERROR,
				"CollectionPolicyReconciler_restartCollectors",
				"Error handling disabled collectors change",
				err,
				map[string]string{
					"current_config":   fmt.Sprintf("%v", r.CurrentConfig),
					"new_config":       fmt.Sprintf("%v", newConfig),
					"zxporter_version": version.Get().String(),
				},
			)
			// Continue with other updates despite error
		}
	}

	// Identify which collectors need to be restarted
	affectedCollectors := r.identifyAffectedCollectors(r.CurrentConfig, newConfig)

	// If affectedCollectors is nil, it signals a full restart is needed
	if affectedCollectors == nil {
		logger.Info("Major configuration change detected, performing full restart")
		r.TelemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_WARN,
			"CollectionPolicyReconciler_restartCollectors",
			"Major configuration change detected, performing full restart",
			nil,
			map[string]string{
				"current_config":   fmt.Sprintf("%v", r.CurrentConfig),
				"new_config":       fmt.Sprintf("%v", newConfig),
				"zxporter_version": version.Get().String(),
			},
		)

		// Suppress liveness during planned restart so the transient Unhealthy
		// window between StopAll and StartAll does not trigger a pod kill.
		if r.HealthManager != nil {
			r.HealthManager.SuppressLiveness(5 * time.Minute)
		}

		// Stop all existing collectors
		if r.CollectionManager != nil {
			logger.Info("Stopping all collectors")
			if err := r.CollectionManager.StopAll(); err != nil {
				logger.Error(err, "Error stopping collection manager")
				r.TelemetryLogger.Report(
					gen.LogLevel_LOG_LEVEL_ERROR,
					"CollectionPolicyReconciler_restartCollectors",
					"Error stopping collection manager",
					fmt.Errorf("error stopping collection manager"),
					map[string]string{
						"current_config":   fmt.Sprintf("%v", r.CurrentConfig),
						"new_config":       fmt.Sprintf("%v", newConfig),
						"zxporter_version": version.Get().String(),
					},
				)
			}
		}

		// Reset state
		r.IsRunning = false
		r.CollectionManager = nil
		r.CurrentConfig = nil

		// Initialize with new config
		r.TelemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_WARN,
			"CollectionPolicyReconciler_restartCollectors",
			"Initialize collectors with new config due to major config changes",
			nil,
			map[string]string{
				"current_config":   fmt.Sprintf("%v", r.CurrentConfig),
				"new_config":       fmt.Sprintf("%v", newConfig),
				"zxporter_version": version.Get().String(),
			},
		)
		return r.initializeCollectors(ctx, newConfig)
	}

	// If no collectors need to be restarted, just update the config
	if len(affectedCollectors) == 0 {
		logger.Info("No collectors affected by this configuration change")
		r.TelemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_INFO,
			"CollectionPolicyReconciler_restartCollectors",
			"No collectors affected by this configuration change",
			nil,
			map[string]string{
				"current_config":   fmt.Sprintf("%v", r.CurrentConfig),
				"new_config":       fmt.Sprintf("%v", newConfig),
				"zxporter_version": version.Get().String(),
			},
		)
		r.CurrentConfig = newConfig
		return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
	}

	logger.Info(
		"Performing selective restart of affected collectors",
		"affectedCount",
		len(affectedCollectors),
	)
	r.TelemetryLogger.Report(
		gen.LogLevel_LOG_LEVEL_WARN,
		"CollectionPolicyReconciler_restartCollectors",
		"Performing selective restart of affected collectors",
		nil,
		map[string]string{
			"affected_count":      fmt.Sprintf("%v", len(affectedCollectors)),
			"affected_collectors": fmt.Sprintf("%v", affectedCollectors),
			"zxporter_version":    version.Get().String(),
		},
	)

	// Get collector registry from CollectionManager
	collectorTypes := r.CollectionManager.GetCollectorTypes()

	// Create a mapping of collector type string to ResourceType
	collectorTypeMap := make(map[string]collector.ResourceType)
	for _, resType := range collector.AllResourceTypes() {
		collectorTypeMap[resType.String()] = resType
	}

	// Stop only the affected collectors
	for _, collectorType := range collectorTypes {
		if affected := affectedCollectors[collectorType]; affected {
			logger.Info("Stopping collector due to configuration change", "type", collectorType)
			if err := r.CollectionManager.StopCollector(collectorType); err != nil {
				logger.Error(err, "Error stopping collector", "type", collectorType)
				// Continue with other collectors even if there's an error
			}
		}
	}

	// Update the current config
	r.CurrentConfig = newConfig

	// Restart the telemetry sender if it exists
	if r.TelemetrySender != nil {
		logger.Info("Stopping telemetry sender for restart")
		if err := r.TelemetrySender.Stop(); err != nil {
			logger.Error(err, "Error stopping telemetry sender")
			r.TelemetryLogger.Report(
				gen.LogLevel_LOG_LEVEL_ERROR,
				"CollectionPolicyReconciler_restartCollectors",
				"Error stopping telemetry sender",
				err,
				map[string]string{
					"error_type":       "error_telemetry_sender",
					"zxporter_version": version.Get().String(),
				},
			)
		}

		// Create a new telemetry sender
		r.TelemetrySender = transport.NewTelemetrySender(
			logger.WithName("telemetry"),
			r.Sender.(transport.DakrClient),
			r.TelemetryMetrics,
			15*time.Second, // Send metrics every 15 seconds
			r.HealthManager,
		)

		if err := r.TelemetrySender.Start(ctx); err != nil {
			logger.Error(err, "Failed to restart telemetry sender")
			r.TelemetryLogger.Report(
				gen.LogLevel_LOG_LEVEL_ERROR,
				"CollectionPolicyReconciler_restartCollectors",
				"Failed to restart telemetry sender",
				err,
				map[string]string{
					"error_type":       "error_telemetry_sender",
					"zxporter_version": version.Get().String(),
				},
			)
		} else {
			logger.Info("Successfully restarted telemetry sender")
		}
	}

	// Now recreate and restart the affected collectors
	clientConfig := ctrl.GetConfigOrDie()
	metricsClient, err := metricsv1.NewForConfig(clientConfig)
	if err != nil {
		r.TelemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_ERROR,
			"CollectionPolicyReconciler_restartCollectors",
			"Failed to create metrics client, some collectors may be limited",
			err,
			map[string]string{
				"client_config":    fmt.Sprintf("%v", clientConfig),
				"zxporter_version": version.Get().String(),
			},
		)
		logger.Error(err, "Failed to create metrics client, some collectors may be limited")
	}

	// This is a simplified version of registerResourceCollectors but only for affected collectors
	for collectorType := range affectedCollectors {
		var replacedCollector collector.ResourceCollector

		// Recreate the collector with new configuration based on type
		switch collectorType {
		case "pod":
			replacedCollector = collector.NewPodCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedPods,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "deployment":
			replacedCollector = collector.NewDeploymentCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedDeployments,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "stateful_set":
			replacedCollector = collector.NewStatefulSetCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedStatefulSets,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "replica_set":
			replacedCollector = collector.NewReplicaSetCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedReplicaSet,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "daemon_set":
			replacedCollector = collector.NewDaemonSetCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedDaemonSets,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "service":
			replacedCollector = collector.NewServiceCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedServices,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "container_resource":
			replacedCollector = collector.NewContainerResourceCollector(
				r.K8sClient,
				metricsClient,
				collector.ContainerResourceCollectorConfig{
					UpdateInterval:    newConfig.UpdateInterval,
					DisableGPUMetrics: newConfig.DisableGPUMetrics,
				},
				newConfig.TargetNamespaces,
				newConfig.ExcludedPods,
				collector.DefaultMaxBatchSize,
				newConfig.UpdateInterval,
				logger,
				r.TelemetryMetrics,
				r.TelemetryLogger,
			)
		case "node":
			replacedCollector = collector.NewNodeCollector(
				r.K8sClient,
				metricsClient,
				collector.NodeCollectorConfig{
					UpdateInterval:               newConfig.UpdateInterval,
					DisableGPUMetrics:            newConfig.DisableGPUMetrics,
					MaxConcurrentNodeCollections: newConfig.NodeMetricsConcurrency,
					NodemonRequestTimeout:        newConfig.NodemonRequestTimeout,
					KubeletFallbackTimeout:       newConfig.KubeletFallbackTimeout,
				},
				newConfig.ExcludedNodes,
				collector.DefaultMaxBatchSize,
				newConfig.UpdateInterval,
				logger,
				r.TelemetryMetrics,
				r.TelemetryLogger,
			)
		case "persistent_volume_claim":
			replacedCollector = collector.NewPersistentVolumeClaimCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedPVCs,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "persistent_volume":
			replacedCollector = collector.NewPersistentVolumeCollector(
				r.K8sClient,
				newConfig.ExcludedPVs,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "pvc_metrics":
			replacedCollector = collector.NewPersistentVolumeClaimMetricsCollector(
				r.K8sClient,
				collector.PersistentVolumeClaimMetricsCollectorConfig{
					UpdateInterval: newConfig.UpdateInterval,
				},
				newConfig.TargetNamespaces,
				newConfig.ExcludedPVCs,
				collector.DefaultMaxBatchSize,
				newConfig.UpdateInterval,
				logger,
				r.TelemetryMetrics,
				r.TelemetryLogger,
			)
		case "event":
			replacedCollector = collector.NewEventCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedEvents,
				10,             // maxEventsPerType - keeping existing value
				10*time.Minute, // retentionPeriod - keeping existing value
				400,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "job":
			replacedCollector = collector.NewJobCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedJobs,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "cron_job":
			replacedCollector = collector.NewCronJobCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedCronJobs,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "replication_controller":
			replacedCollector = collector.NewReplicationControllerCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedReplicationControllers,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "ingress":
			replacedCollector = collector.NewIngressCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedIngresses,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "ingress_class":
			replacedCollector = collector.NewIngressClassCollector(
				r.K8sClient,
				newConfig.ExcludedIngressClasses,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "network_policy":
			replacedCollector = collector.NewNetworkPolicyCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedNetworkPolicies,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "endpoints":
			replacedCollector = collector.NewEndpointCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedEndpoints,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "service_account":
			replacedCollector = collector.NewServiceAccountCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedServiceAccounts,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "limit_range":
			replacedCollector = collector.NewLimitRangeCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedLimitRanges,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "resource_quota":
			replacedCollector = collector.NewResourceQuotaCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedResourceQuotas,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "horizontal_pod_autoscaler":
			replacedCollector = collector.NewHorizontalPodAutoscalerCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedHPAs,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "vertical_pod_autoscaler":
			replacedCollector = collector.NewVerticalPodAutoscalerCollector(
				r.DynamicClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedVPAs,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "role":
			replacedCollector = collector.NewRoleCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedRoles,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "role_binding":
			replacedCollector = collector.NewRoleBindingCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedRoleBindings,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "cluster_role":
			replacedCollector = collector.NewClusterRoleCollector(
				r.K8sClient,
				newConfig.ExcludedClusterRoles,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "cluster_role_binding":
			replacedCollector = collector.NewClusterRoleBindingCollector(
				r.K8sClient,
				newConfig.ExcludedClusterRoleBindings,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "pod_disruption_budget":
			replacedCollector = collector.NewPodDisruptionBudgetCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedPDBs,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "storage_class":
			replacedCollector = collector.NewStorageClassCollector(
				r.K8sClient,
				newConfig.ExcludedStorageClasses,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "csi_node":
			replacedCollector = collector.NewCSINodeCollector(
				r.K8sClient,
				newConfig.ExcludedNodes,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "karpenter":
			replacedCollector = collector.NewKarpenterCollector(
				r.DynamicClient,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "karpenter-settings":
			replacedCollector = collector.NewKarpenterSettingsCollector(
				r.DynamicClient,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "kyverno_policy":
			replacedCollector = collector.NewKyvernoPolicyCollector(
				r.DynamicClient,
				r.DiscoveryClient,
				newConfig.TargetNamespaces,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "kyverno_policy_report":
			replacedCollector = collector.NewKyvernoPolicyReportCollector(
				r.DynamicClient,
				newConfig.TargetNamespaces,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "gatekeeper_constraint_template":
			replacedCollector = collector.NewGatekeeperConstraintTemplateCollector(
				r.DynamicClient,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "gatekeeper_constraint":
			replacedCollector = collector.NewGatekeeperConstraintCollector(
				r.DynamicClient,
				r.DiscoveryClient,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "external_resource":
			replacedCollector = collector.NewExternalResourceCollector(
				r.DynamicClient,
				r.DiscoveryClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedNamespaces,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case collector.CustomConfigMap.String():
			custom, enabled := r.newCustomConfigMapCollector(logger, newConfig)
			if !enabled {
				continue
			}
			replacedCollector = custom
		case "mig_parted_config":
			replacedCollector = collector.NewMigPartedConfigCollector(
				r.K8sClient,
				newConfig.MigPartedConfigMapName,
				newConfig.MigPartedConfigMapNamespace,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "cluster_autoscaler_status":
			replacedCollector = collector.NewClusterAutoscalerStatusCollector(
				r.K8sClient,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "datadog":
			replacedCollector = collector.NewDatadogCollector(
				r.DynamicClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedDatadogReplicaSets,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "argo_rollouts":
			replacedCollector = collector.NewArgoRolloutsCollector(
				r.DynamicClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedArgoRollouts,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "custom_resource_definition":
			replacedCollector = collector.NewCRDCollector(
				r.ApiExtensions,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "keda_scaled_job":
			replacedCollector = collector.NewScaledJobCollector(
				r.KEDAClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedKedaScaledJobs,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "keda_scaled_object":
			replacedCollector = collector.NewScaledObjectCollector(
				r.KEDAClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedKedaScaledObjects,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "cluster_snapshot":
			replacedCollector = snap.NewClusterSnapshotter(
				r.K8sClient,
				r.KEDAClient,
				r.DynamicClient,
				r.MetadataClient,
				newConfig.ClusterSnapshotInterval,
				r.Sender,
				r.CollectionManager,
				newConfig.TargetNamespaces,
				newConfig.ExcludedPods,
				newConfig.ExcludedNodes,
				logger,
			)
		case "csi_driver":
			replacedCollector = collector.NewCSIDriverCollector(
				r.K8sClient,
				newConfig.ExcludedCSIDrivers,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "csi_storage_capacity":
			replacedCollector = collector.NewCSIStorageCapacityCollector(
				r.K8sClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedCSIStorageCapacities,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "volume_attachment":
			replacedCollector = collector.NewVolumeAttachmentCollector(
				r.K8sClient,
				newConfig.ExcludedVolumeAttachments,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "runtime_class":
			replacedCollector = collector.NewRuntimeClassCollector(
				r.K8sClient,
				newConfig.ExcludedRuntimeClasses,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "kubeflow_notebook":
			replacedCollector = collector.NewKubeflowNotebookCollector(
				r.DynamicClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedKubeflowNotebooks,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "volcano_job":
			replacedCollector = collector.NewVolcanoJobCollector(
				r.DynamicClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedVolcanoJobs,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "spark_application":
			replacedCollector = collector.NewSparkApplicationCollector(
				r.DynamicClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedSparkApplications,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "scheduled_spark_application":
			replacedCollector = collector.NewScheduledSparkApplicationCollector(
				r.DynamicClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedScheduledSparkApplications,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "workload_recommendation":
			// WorkloadRecommendation collector for syncing in-cluster recommendations back to control plane
			replacedCollector = collector.NewWorkloadRecommendationCollector(
				r.DynamicClient,
				newConfig.TargetNamespaces,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "workload_rule":
			// WorkloadRule collector for syncing OOM events back to control plane
			replacedCollector = collector.NewWorkloadRuleCollector(
				r.DynamicClient,
				newConfig.TargetNamespaces,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "workload_optimization_policy":
			replacedCollector = collector.NewWorkloadOptimizationPolicyCollector(
				r.DynamicClient,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "cnpg_cluster":
			replacedCollector = collector.NewCNPGCollector(
				r.DynamicClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedCNPGClusters,
				collector.DefaultMaxBatchSize,
				newConfig.UpdateInterval,
				logger,
				r.TelemetryLogger,
			)
		case collector.WorkerDeployment.String():
			replacedCollector = collector.NewWorkerDeploymentCollector(
				r.DynamicClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedWorkerDeployments,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case collector.CronWorkflow.String():
			replacedCollector = collector.NewCronWorkflowCollector(
				r.DynamicClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedCronWorkflows,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case collector.ArgoWorkflow.String():
			replacedCollector = collector.NewArgoWorkflowCollector(
				r.DynamicClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedCronWorkflows,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case collector.ArgoCDApplication.String():
			replacedCollector = collector.NewArgoCDApplicationCollector(
				r.DynamicClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedArgoCDApplications,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case collector.ArgoCDApplicationSet.String():
			replacedCollector = collector.NewArgoCDApplicationSetCollector(
				r.DynamicClient,
				newConfig.TargetNamespaces,
				newConfig.ExcludedArgoCDApplicationSets,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case collector.FlaggerCanary.String():
			replacedCollector = collector.NewFlaggerResourceCollector(
				r.DynamicClient,
				collector.FlaggerCanaryGVR,
				collector.FlaggerCanary,
				newConfig.TargetNamespaces,
				newConfig.ExcludedFlaggerCanaries,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case collector.FlaggerMetricTemplate.String():
			replacedCollector = collector.NewFlaggerResourceCollector(
				r.DynamicClient,
				collector.FlaggerMetricTemplateGVR,
				collector.FlaggerMetricTemplate,
				newConfig.TargetNamespaces,
				newConfig.ExcludedFlaggerMetricTemplates,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case collector.FlaggerAlertProvider.String():
			replacedCollector = collector.NewFlaggerResourceCollector(
				r.DynamicClient,
				collector.FlaggerAlertProviderGVR,
				collector.FlaggerAlertProvider,
				newConfig.TargetNamespaces,
				newConfig.ExcludedFlaggerAlertProviders,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case "scheduler_placement_metric":
			replacedCollector = collector.NewSchedulerMetricsCollector(
				r.K8sClient,
				collector.NewSchedulerMetricsHTTPClientOrFailing(logger),
				newConfig.SchedulerMetricsScrapeInterval,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			)
		case collector.KedaScalerMetrics.String():
			// Rebuild with the (possibly changed) KEDA metrics endpoint so a
			// KEDA_METRICS_ENDPOINT change actually takes effect. Without this
			// case the collector is stopped above but never recreated.
			replacedCollector = collector.NewKedaScalerMetricsCollector(
				collector.KedaScalerMetricsConfig{Endpoint: newConfig.KEDAMetricsEndpoint},
				r.KEDAClient,
				r.DakrClient,
				logger,
				r.TelemetryLogger,
			)
		default:
			logger.Info("Collector type not handled in selective restart", "type", collectorType)
			continue
		}

		// Check if collector is available
		if !replacedCollector.IsAvailable(ctx) {
			logger.Info("Collector not available, skipping restart", "type", collectorType)
			continue
		}

		// Register the new collector
		if err := r.CollectionManager.RegisterCollector(replacedCollector); err != nil {
			logger.Error(err, "Failed to register collector", "type", collectorType)
			continue
		}

		// Start the collector
		// Start by the key RegisterCollector stored it under, as retryPendingCollectors does.
		if err := r.CollectionManager.StartCollector(ctx, replacedCollector.GetType()); err != nil {
			logger.Error(err, "Failed to start collector", "type", collectorType)
			r.TelemetryLogger.Report(
				gen.LogLevel_LOG_LEVEL_ERROR,
				"CollectionPolicyReconciler_restartCollectors",
				"Failed to start collector",
				err,
				map[string]string{
					"event_type":       "resource_collectors_restart_failed",
					"collector_type":   collectorType,
					"zxporter_version": version.Get().String(),
				},
			)
			r.requeueFailedStart(logger, replacedCollector.GetType(), collectorType, metricsClient)
		} else {
			r.TelemetryLogger.Report(
				gen.LogLevel_LOG_LEVEL_INFO,
				"CollectionPolicyReconciler_restartCollectors",
				"Successfully restarted collector",
				nil,
				map[string]string{
					"event_type":       "resource_collectors_restart_succeed",
					"collector_type":   collectorType,
					"zxporter_version": version.Get().String(),
				},
			)
			logger.Info("Successfully restarted collector", "type", collectorType)

			// Re-wire the MPA publisher / OOM reconciler (pod), disruption sources
			// (event) and NodeClaim lookup (node) into the replacement.
			r.rewireCollector(collectorType)
		}
	}

	logger.Info("Completed selective restart of collectors")
	r.TelemetryLogger.Report(
		gen.LogLevel_LOG_LEVEL_INFO,
		"CollectionPolicyReconciler_restartCollectors",
		"Completed selective restart of collectors",
		nil,
		map[string]string{
			"affected_count":   fmt.Sprintf("%v", len(affectedCollectors)),
			"zxporter_version": version.Get().String(),
		},
	)
	return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
}

// initializeCollectors coordinates the setup and startup of all collectors
func (r *CollectionPolicyReconciler) initializeCollectors(
	ctx context.Context,
	config *PolicyConfig,
) (ctrl.Result, error) {
	logger := r.Log.WithName("initialize")
	logger.Info("Initializing collectors", "config", fmt.Sprintf("%+v", config))

	// Set before any collector starts, so their first batches already follow
	// it. A change of this setting always lands here: identifyAffectedCollectors
	// turns it into a full restart.
	r.stripEnvVars.Store(config.DisableEnvVarCollection)
	logger.Info("Env var collection", "disabled", config.DisableEnvVarCollection)

	// Setup collection manager and basic services
	if err := r.setupCollectionManager(ctx, config, logger); err != nil {
		if r.TelemetryLogger != nil {
			r.TelemetryLogger.Report(
				gen.LogLevel_LOG_LEVEL_ERROR,
				"CollectionPolicyReconciler_initializeCollectors",
				"Failed to setup collection manager and basic services",
				err,
				map[string]string{
					"error_type":       "collection_manager_setup_failed",
					"dakr_url":         config.DakrURL,
					"zxporter_version": version.Get().String(),
				},
			)
		}
		return ctrl.Result{}, err
	}

	// Setup and start MPA Server
	if err := r.setupMpaServer(ctx, config); err != nil {
		logger.Error(err, "Failed to setup MPA server")
		// Not fatal
	}

	// Start OOM reconciler and wire MPA publisher into PodCollector.
	// Both depend on MpaServer being set up first.
	r.setupOOMDetection(config)

	r.TelemetryLogger.Report(
		gen.LogLevel_LOG_LEVEL_INFO,
		"CollectionPolicyReconciler_initializeCollectors",
		"Successfully setup collection manager and basic services",
		nil,
		map[string]string{
			"event_type":       "collection_manager_setup_success",
			"dakr_url":         config.DakrURL,
			"zxporter_version": version.Get().String(),
		},
	)

	// First register and start only the cluster collector
	clusterCollector, err := r.setupClusterCollector(ctx, logger, config)
	if err != nil {
		if r.TelemetryLogger != nil {
			r.TelemetryLogger.Report(
				gen.LogLevel_LOG_LEVEL_ERROR,
				"CollectionPolicyReconciler_initializeCollectors",
				"Failed to setup cluster collector",
				err,
				map[string]string{
					"error_type":       "cluster_collector_setup_failed",
					"zxporter_version": version.Get().String(),
				},
			)
		}
		return ctrl.Result{}, err
	}

	if r.TelemetryLogger != nil {
		r.TelemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_INFO,
			"CollectionPolicyReconciler_initializeCollectors",
			"Successfully setup cluster collector",
			nil,
			map[string]string{
				"event_type":       "cluster_collector_setup_success",
				"zxporter_version": version.Get().String(),
			},
		)
	}

	// Wait for cluster data to be sent to Dakr
	registrationResult := r.waitForClusterRegistration(ctx, logger)
	if registrationResult != nil {
		r.TelemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_ERROR,
			"CollectionPolicyReconciler_initializeCollectors",
			"Failed to register cluster with Dakr",
			fmt.Errorf("cluster registration failed or timed out"),
			map[string]string{
				"error_type":       "cluster_registration_failed",
				"dakr_url":         config.DakrURL,
				"zxporter_version": version.Get().String(),
			},
		)
		// Clean up and return the error result
		r.cleanupOnFailure(logger)
		return *registrationResult, fmt.Errorf("failed to register cluster with Dakr")
	}

	r.TelemetryLogger.Report(
		gen.LogLevel_LOG_LEVEL_INFO,
		"CollectionPolicyReconciler_initializeCollectors",
		"Successfully registered cluster with Dakr",
		nil,
		map[string]string{
			"event_type":       "cluster_registration_success",
			"dakr_url":         config.DakrURL,
			"zxporter_version": version.Get().String(),
		},
	)

	// Register and start all other collectors
	if err := r.setupAllCollectors(ctx, logger, config, clusterCollector); err != nil {
		return ctrl.Result{}, err
	}

	// Start processing collected resources
	logger.Info("Starting resource processing workers", "count", config.NumResourceProcessors)
	for i := 0; i < config.NumResourceProcessors; i++ {
		workerID := i
		go func() {
			workerLogger := logger.WithValues("resourceProcessorSenderID", workerID)
			r.processCollectedResources(ctx, workerLogger)
		}()
	}

	// Update current config
	r.CurrentConfig = config
	r.IsRunning = true

	logger.Info("Successfully started all collectors")
	return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
}

// setupCollectionManager initializes the collection manager and sender
//
//nolint:unparam
func (r *CollectionPolicyReconciler) setupCollectionManager(
	ctx context.Context,
	config *PolicyConfig,
	logger logr.Logger,
) error {
	// Create collection config
	collectionConfig := &collector.CollectionConfig{
		Namespaces:         config.TargetNamespaces,
		ExcludedNamespaces: config.ExcludedNamespaces,
		ExcludedPods:       config.ExcludedPods,
		BufferSize:         config.BufferSize,
	}

	// Create collection manager
	r.CollectionManager = collector.NewCollectionManager(
		collectionConfig,
		r.K8sClient,
		r.TelemetryMetrics,
		logger.WithName("collection-manager"),
		r.TelemetryLogger,
		r.HealthManager,
	)

	// Create and start the telemetry sender
	r.TelemetrySender = transport.NewTelemetrySender(
		logger.WithName("telemetry"),
		r.DakrClient, // Use the dakrClient directly
		r.TelemetryMetrics,
		15*time.Second, // Send metrics every 15 seconds
		r.HealthManager,
	)

	if err := r.TelemetrySender.Start(ctx); err != nil {
		logger.Error(err, "Failed to start telemetry sender")
		// Continue even if telemetry sender fails to start
	} else {
		logger.Info("Started telemetry sender")
	}

	return nil
}

// setupMpaServer initializes and starts the gRPC server
func (r *CollectionPolicyReconciler) setupMpaServer(ctx context.Context, config *PolicyConfig) error {
	if r.MpaServer != nil {
		return nil
	}

	var historicalProvider collector.HistoricalPercentileProvider
	if config != nil && r.DakrClient != nil {
		fetcher := r.DakrClient.NewPercentileFetcher()
		cache := collector.NewHistoricalPercentileCache(r.Log, fetcher, "" /* clusterID resolved from auth token */, r.HealthManager)
		go cache.Start(ctx)
		historicalProvider = cache
		r.Log.Info("Historical percentile cache started with DAKR fetcher")
	}

	r.MpaServer = server.NewMpaServer(r.Log, historicalProvider, r.HealthManager)
	return r.MpaServer.Start(r.MpaServerPort)
}

// setupOOMDetection starts the OOM reconciler and wires the MPA publisher
// into the PodCollector so OOM events reach the operator via both the real-time
// informer path and the periodic sweep fallback.
func (r *CollectionPolicyReconciler) setupOOMDetection(config *PolicyConfig) {
	if r.MpaServer == nil {
		return
	}

	// Wire MPA publisher into PodCollector (if it's running) so the real-time
	// informer path can publish OOM events directly to the operator.
	if r.CollectionManager != nil {
		r.wireMpaPublisherIntoPodCollector()
	}

	// Start periodic OOM reconciler
	if r.oomReconciler == nil {
		namespaces := config.TargetNamespaces
		r.oomReconciler = collector.NewOOMReconciler(
			r.K8sClient,
			namespaces,
			r.MpaServer,
			r.Log,
		)

		// Also wire the reconciler into PodCollector for dedup, and into the
		// EventCollector for pods whose sandbox cannot start for lack of memory
		r.wireOOMReconcilerIntoPodCollector()
		r.wireOOMReconcilerIntoEventCollector()

		ctx, cancel := context.WithCancel(context.Background())
		r.oomReconcilerCancel = cancel
		go r.oomReconciler.Start(ctx)
		r.Log.Info("OOM reconciler started")
	}
}

// wireMpaPublisherIntoPodCollector sets the MPA publisher on the PodCollector
// so real-time OOM events are published directly to the operator's gRPC stream.
func (r *CollectionPolicyReconciler) wireMpaPublisherIntoPodCollector() {
	rc := r.CollectionManager.GetCollector("pod")
	if rc == nil {
		return
	}
	if pc, ok := rc.(*collector.PodCollector); ok {
		pc.SetMpaPublisher(r.MpaServer)
		r.Log.Info("Wired MPA publisher into PodCollector for direct OOM delivery")
	}
}

// wireOOMReconcilerIntoPodCollector sets the OOM reconciler on the PodCollector
// for cross-path deduplication (informer path marks OOMs as seen so sweep skips them).
func (r *CollectionPolicyReconciler) wireOOMReconcilerIntoPodCollector() {
	if r.CollectionManager == nil || r.oomReconciler == nil {
		return
	}
	rc := r.CollectionManager.GetCollector("pod")
	if rc == nil {
		return
	}
	if pc, ok := rc.(*collector.PodCollector); ok {
		pc.SetOOMReconciler(r.oomReconciler)
		r.Log.Info("Wired OOM reconciler into PodCollector for deduplication")
	}
}

// wireOOMReconcilerIntoEventCollector hands the EventCollector's pod sandbox
// start failures to the OOM reconciler, which reports the ones caused by a pod
// memory limit too small for the sandbox to start.
func (r *CollectionPolicyReconciler) wireOOMReconcilerIntoEventCollector() {
	if r.CollectionManager == nil || r.oomReconciler == nil {
		return
	}
	rc := r.CollectionManager.GetCollector("event")
	if rc == nil {
		return
	}
	if ec, ok := rc.(*collector.EventCollector); ok {
		ec.SetSandboxOOMHandler(r.oomReconciler)
		r.Log.Info("Wired OOM reconciler into EventCollector for sandbox OOM detection")
	}
}

// wireDisruptionSourcesIntoEventCollector gives the EventCollector a handle on the
// CollectionManager so it can read the PDB, node and Karpenter collectors' caches when it
// sees a Karpenter DisruptionBlocked event, and say *why* disruption was blocked instead
// of just that it was.
//
// The handle is the manager rather than the three collectors themselves so that the lookup
// happens per event: restartCollectors swaps collectors in place, and a direct pointer
// would keep reading a stopped collector's frozen cache.
func (r *CollectionPolicyReconciler) wireDisruptionSourcesIntoEventCollector() {
	if r.CollectionManager == nil {
		return
	}
	rc := r.CollectionManager.GetCollector("event")
	if rc == nil {
		return
	}
	if ec, ok := rc.(*collector.EventCollector); ok {
		ec.SetDisruptionSources(r.CollectionManager)
		r.Log.Info("Wired disruption sources into EventCollector for DisruptionBlocked classification")
	}
}

// wireNodeClaimSourceIntoNodeCollector gives the node collector its view of the Karpenter
// collector's NodeClaim cache, which its Cluster Autoscaler time-to-Ready fallback uses as
// a backstop for deciding whether a Node is already covered by a NodeClaim.
func (r *CollectionPolicyReconciler) wireNodeClaimSourceIntoNodeCollector() {
	if r.CollectionManager == nil {
		return
	}
	rc := r.CollectionManager.GetCollector("node")
	if rc == nil {
		return
	}
	if nc, ok := rc.(*collector.NodeCollector); ok {
		nc.SetNodeClaimSource(r.CollectionManager)
		r.Log.Info("Wired NodeClaim source into NodeCollector for node lifecycle fallback")
	}
}

// setupClusterCollector creates and starts just the cluster collector
func (r *CollectionPolicyReconciler) setupClusterCollector(
	ctx context.Context,
	logger logr.Logger,
	config *PolicyConfig,
) (collector.ResourceCollector, error) {
	logger.Info("First registering and starting cluster collector")

	// Create metrics client
	clientConfig := ctrl.GetConfigOrDie()
	metricsClient, err := metricsv1.NewForConfig(clientConfig)
	if err != nil {
		r.TelemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_ERROR,
			"CollectionPolicyReconciler_setupClusterCollector",
			"Failed to create metrics client",
			err,
			map[string]string{
				"client_config":    fmt.Sprintf("%v", clientConfig),
				"zxporter_version": version.Get().String(),
			},
		)
		logger.Error(err, "Failed to create metrics client")
	}

	// Create and register cluster collector with provider detection
	providerDetector := provider.NewDetector(
		logger,
		r.K8sClient,
		provider.WithKubeContextName(config.KubeContextName),
	)
	detectedProvider, err := providerDetector.DetectProvider(ctx)
	if err != nil {
		logger.Error(
			err,
			"Failed to detect cloud provider, collector will have limited functionality",
		)
	}

	// Create the cluster collector
	clusterCollector := collector.NewClusterCollector(
		r.K8sClient,
		metricsClient,
		detectedProvider,
		30*time.Minute,
		logger,
		r.TelemetryLogger,
	)

	// Register only the cluster collector initially
	if err := r.CollectionManager.RegisterCollector(clusterCollector); err != nil {
		logger.Error(err, "Failed to register cluster collector")
		return nil, err
	}

	// Start the collection manager with just the cluster collector
	if err := r.CollectionManager.StartAll(ctx); err != nil {
		logger.Error(err, "Failed to start collection manager")
		return nil, err
	}

	return clusterCollector, nil
}

// waitForClusterRegistration waits for cluster data to be sent to Dakr
func (r *CollectionPolicyReconciler) waitForClusterRegistration(
	ctx context.Context,
	logger logr.Logger,
) *ctrl.Result {
	clusterRegisteredCh := make(chan struct{})
	clusterFailedCh := make(chan struct{})

	// TODO: make it as config
	clusterTimeoutCh := time.After(2 * time.Minute) // Timeout after 2 minutes

	go r.monitorClusterRegistration(ctx, logger, clusterRegisteredCh, clusterFailedCh)

	// Wait for registration to complete, fail, or timeout
	select {
	case <-clusterRegisteredCh:
		logger.Info("Cluster registration completed, proceeding with other collectors")
		r.TelemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_INFO,
			"CollectionPolicyReconciler_waitForClusterRegistration",
			"Cluster registration completed, proceeding with other collectors",
			nil,
			map[string]string{
				"error_type":       "cluster_registration_succeed",
				"zxporter_version": version.Get().String(),
			},
		)
		return nil
	case <-clusterFailedCh:
		logger.Error(
			nil,
			"Cluster data registration failed after maximum attempts, operator entering error state",
		)
		return &ctrl.Result{Requeue: true, RequeueAfter: 1 * time.Minute}
	case <-clusterTimeoutCh:
		logger.Info("Timeout waiting for cluster data")
		r.TelemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_ERROR,
			"CollectionPolicyReconciler_waitForClusterRegistration",
			"Timeout waiting for cluster data",
			fmt.Errorf("timeout waiting for cluster data"),
			map[string]string{
				"error_type":       "cluster_registration_failed",
				"zxporter_version": version.Get().String(),
			},
		)
		return &ctrl.Result{Requeue: true, RequeueAfter: 1 * time.Minute}
	case <-ctx.Done():
		logger.Info("Context cancelled while waiting for cluster data")
		return &ctrl.Result{Requeue: true, RequeueAfter: 1 * time.Minute}
	}
}

// monitorClusterRegistration watches for cluster data and sends it to Dakr
func (r *CollectionPolicyReconciler) monitorClusterRegistration(
	ctx context.Context,
	logger logr.Logger,
	clusterRegisteredCh chan<- struct{},
	clusterFailedCh chan<- struct{},
) {
	logger.Info("Waiting for cluster data to be sent to Dakr")
	resourceChan := r.CollectionManager.GetCombinedChannel()

	select {
	case resources, ok := <-resourceChan:
		if !ok {
			// Channel closed unexpectedly
			logger.Error(nil, "Resource channel closed while waiting for cluster data")
			r.TelemetryLogger.Report(
				gen.LogLevel_LOG_LEVEL_ERROR,
				"CollectionPolicyReconciler_monitorClusterRegistration",
				"Resource channel closed while waiting for cluster data",
				fmt.Errorf("resourceChan closed unexpectedly"),
				map[string]string{
					"error_type":       "cluster_registration_failed",
					"zxporter_version": version.Get().String(),
				},
			)
			close(clusterFailedCh)
			return
		}

		// Only process cluster resources at this stage
		if len(resources) == 1 && resources[0].ResourceType == collector.Cluster {
			// Send the cluster data to Dakr
			_, err := r.Sender.Send(ctx, r.markEnvVarStripping(resources)[0])
			if err != nil {
				logger.Error(err, "Failed to send cluster data")
				r.TelemetryLogger.Report(
					gen.LogLevel_LOG_LEVEL_ERROR,
					"CollectionPolicyReconciler_monitorClusterRegistration",
					"Failed to send cluster data for cluster registration",
					err,
					map[string]string{
						"error_type":       "cluster_registration_failed",
						"zxporter_version": version.Get().String(),
					},
				)
				close(clusterFailedCh)
				return
				// Continue waiting for next attempt
			} else {
				logger.Info("Successfully sent cluster data to Dakr")
				r.TelemetryLogger.Report(
					gen.LogLevel_LOG_LEVEL_INFO,
					"CollectionPolicyReconciler_monitorClusterRegistration",
					"Successfully sent cluster data to Dakr",
					nil,
					map[string]string{
						"event_type":       "cluster_data_sent",
						"zxporter_version": version.Get().String(),
					},
				)
				close(clusterRegisteredCh)
				return
			}
		} else {
			rLength := len(resources)
			rType := collector.Unknown
			if rLength == 1 {
				rType = resources[0].ResourceType
			}
			r.TelemetryLogger.Report(
				gen.LogLevel_LOG_LEVEL_ERROR,
				"CollectionPolicyReconciler_monitorClusterRegistration",
				"non cluster resource received",
				fmt.Errorf("expected cluster resource, got non cluster resource"),
				map[string]string{
					"error_type":       "cluster_registration_failed",
					"zxporter_version": version.Get().String(),
				},
			)
			logger.Error(fmt.Errorf("non cluster resource received"),
				"unexpected resource encountered when expecting single cluster resource",
				zap.String("resource_type", rType.String()),
				zap.Int("resources_length", rLength),
			)
			close(clusterFailedCh)
			return
		}

	case <-ctx.Done():
		logger.Info("Context cancelled while monitoring cluster registration")
		close(clusterFailedCh)
		return
	}
}

// cleanupOnFailure stops all components and resets state on failure
func (r *CollectionPolicyReconciler) cleanupOnFailure(logger logr.Logger) {
	// Clean up resources
	if r.CollectionManager != nil {
		if err := r.CollectionManager.StopAll(); err != nil {
			logger.Error(err, "Error stopping collection manager during failure")
		}
	}

	if r.TelemetryLogger != nil {
		r.TelemetryLogger.Stop()
		logger.Info("Stopped telemetry logger during failure cleanup.")
	}

	// Stop telemetry sender if it's running
	if r.TelemetrySender != nil {
		if err := r.TelemetrySender.Stop(); err != nil {
			logger.Error(err, "Error stopping telemetry sender during failure")
		}
		r.TelemetrySender = nil
	}

	if r.MpaServer != nil {
		r.MpaServer.Stop()
	}

	// Stop OOM reconciler
	if r.oomReconcilerCancel != nil {
		r.oomReconcilerCancel()
		r.oomReconcilerCancel = nil
		r.oomReconciler = nil
	}

	// Reset state
	r.IsRunning = false
	r.CollectionManager = nil
	r.CurrentConfig = nil

	logger.Info("Cleaned up resources after failure")
}

// setupAllCollectors registers and starts all collectors
func (r *CollectionPolicyReconciler) setupAllCollectors(
	ctx context.Context,
	logger logr.Logger,
	config *PolicyConfig,
	clusterCollector collector.ResourceCollector,
) error {
	logger.Info("Now registering and starting all collectors")

	// Suppress liveness during reconfiguration restart
	if r.HealthManager != nil {
		r.HealthManager.SuppressLiveness(5 * time.Minute)
	}

	// Stop the collection manager to reconfigure with all collectors
	if err := r.CollectionManager.StopAll(); err != nil {
		r.TelemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_ERROR,
			"CollectionPolicyReconciler_setupAllCollectors",
			"Error stopping collection manager",
			err,
			map[string]string{
				"error_type":       "resource_collectors_stopping_failed",
				"zxporter_version": version.Get().String(),
			},
		)
		logger.Error(err, "Error stopping collection manager")
	}

	// Create metrics client if needed for resource collectors
	clientConfig := ctrl.GetConfigOrDie()
	metricsClient, err := metricsv1.NewForConfig(clientConfig)
	if err != nil {
		r.TelemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_ERROR,
			"CollectionPolicyReconciler_setupAllCollectors",
			"Failed to create metrics client, some collectors may be limited",
			err,
			map[string]string{
				"client_config":    fmt.Sprintf("%v", clientConfig),
				"zxporter_version": version.Get().String(),
			},
		)
		logger.Error(err, "Failed to create metrics client, some collectors may be limited")
	}

	// Register all other collectors
	if err := r.registerResourceCollectors(logger, config, metricsClient); err != nil {
		r.TelemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_ERROR,
			"CollectionPolicyReconciler_setupAllCollectors",
			"Failed to register resource collectors",
			err,
			map[string]string{
				"error_type":       "resource_collectors_registration_failed",
				"zxporter_version": version.Get().String(),
			},
		)
		return err
	}

	r.TelemetryLogger.Report(
		gen.LogLevel_LOG_LEVEL_INFO,
		"CollectionPolicyReconciler",
		"Successfully registered all resource collectors",
		nil,
		map[string]string{
			"event_type":       "resource_collectors_registration_success",
			"zxporter_version": version.Get().String(),
		},
	)

	r.wireDisruptionSourcesIntoEventCollector()
	r.wireOOMReconcilerIntoEventCollector()
	r.wireNodeClaimSourceIntoNodeCollector()

	// Start the collection manager with all collectors
	if err := r.CollectionManager.StartAll(ctx); err != nil {
		r.TelemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_ERROR,
			"CollectionPolicyReconciler_setupAllCollectors",
			"Failed to start collection manager with all collectors",
			err,
			map[string]string{
				"error_type":       "resource_collectors_start_all_failed",
				"zxporter_version": version.Get().String(),
			},
		)
		logger.Error(err, "Failed to start collection manager with all collectors")
		return err
	}

	return nil
}

// registerResourceCollectors creates and registers all resource collectors
func (r *CollectionPolicyReconciler) registerResourceCollectors(
	logger logr.Logger,
	config *PolicyConfig,
	metricsClient *metricsv1.Clientset,
) error {
	// Use the shared Prometheus metrics instance from the reconciler

	disabledCollectorsMap := make(map[string]bool)
	for _, collectorType := range config.DisabledCollectors {
		disabledCollectorsMap[collectorType] = true
	}

	collectors := r.resourceCollectorSpecs(logger, config, metricsClient)

	// Register all collectors
	for _, c := range collectors {
		if disabledCollectorsMap[c.name.String()] {
			r.TelemetryLogger.Report(
				gen.LogLevel_LOG_LEVEL_WARN,
				"CollectionPolicyReconciler_registerResourceCollectors",
				"Collector is disabled, skipping registration",
				nil,
				map[string]string{
					"collector_type":   c.name.String(),
					"event_type":       "collector_disabled",
					"zxporter_version": version.Get().String(),
				},
			)
			logger.Info("Skipping disabled collector", "type", c.name.String())
			continue
		}
		if c.collector.IsAvailable(context.Background()) {
			logger.Info("Registering collector", "name", c.name.String())
			if err := r.CollectionManager.RegisterCollector(c.collector); err != nil {
				r.TelemetryLogger.Report(
					gen.LogLevel_LOG_LEVEL_ERROR,
					"CollectionPolicyReconciler_registerResourceCollectors",
					"Failed to register collector",
					err,
					map[string]string{
						"collector_type":   c.name.String(),
						"error_type":       "collector_registration_failed",
						"zxporter_version": version.Get().String(),
					},
				)
				logger.Error(err, "Failed to register collector", "collector", c.name.String())
			} else {
				r.TelemetryLogger.Report(
					gen.LogLevel_LOG_LEVEL_INFO,
					"CollectionPolicyReconciler_registerResourceCollectors",
					"Successfully registered collector",
					nil,
					map[string]string{
						"collector_type":   c.name.String(),
						"event_type":       "collector_registration_success",
						"zxporter_version": version.Get().String(),
					},
				)
				logger.Info("Registered collector", "collector", c.name.String())
			}
		} else {
			r.TelemetryLogger.Report(
				gen.LogLevel_LOG_LEVEL_WARN,
				"CollectionPolicyReconciler_registerResourceCollectors",
				"Collector is not available, skipping registration",
				nil,
				map[string]string{ // Note: we should get the reason why it's not available
					"collector_type":   c.name.String(),
					"event_type":       "collector_not_available",
					"zxporter_version": version.Get().String(),
				},
			)
			logger.Info("Collector not available, skipping registration", "type", c.name.String())

			// Track CRD-based collectors for deferred retry when their CRDs become available
			if c.factory != nil {
				r.pendingMu.Lock()
				r.pendingCollectors = append(r.pendingCollectors, pendingCollector{
					name:    c.name,
					factory: c.factory,
				})
				r.pendingMu.Unlock()
				logger.Info("Added collector to pending retry list", "type", c.name.String())
			}
		}
	}

	return nil
}

// resourceCollectorSpec is one entry of the collector set registerResourceCollectors
// installs.
//
// Invariant: collector.GetType() (and factory().GetType(), when factory is set) equals
// name.String(). The CollectionManager keys collectors by GetType(), while the reconciler
// starts, restarts and disables them by name, so any drift makes those lookups miss.
// TestResourceCollectorSpecs_TypeMatchesName enforces it.
type resourceCollectorSpec struct {
	collector collector.ResourceCollector
	name      collector.ResourceType
	// factory is non-nil for CRD-based collectors that may not be available at startup;
	// it builds a fresh collector for the deferred retry in retryPendingCollectors.
	factory func() collector.ResourceCollector
}

// resourceCollectorSpecs builds the list of collectors to register.
//
//nolint:gocyclo
func (r *CollectionPolicyReconciler) resourceCollectorSpecs(
	logger logr.Logger,
	config *PolicyConfig,
	metricsClient *metricsv1.Clientset,
) []resourceCollectorSpec {
	specs := []resourceCollectorSpec{
		{
			collector: collector.NewEndpointCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedEndpoints,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.Endpoints,
		},
		{
			collector: collector.NewServiceAccountCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedServiceAccounts,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.ServiceAccount,
		},
		{
			collector: collector.NewLimitRangeCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedLimitRanges,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.LimitRange,
		},
		{
			collector: collector.NewResourceQuotaCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedResourceQuotas,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.ResourceQuota,
		},
		{
			collector: collector.NewPersistentVolumeCollector(
				r.K8sClient,
				config.ExcludedPVs,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.PersistentVolume,
		},
		{
			collector: collector.NewPodCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedPods,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.Pod,
		},
		{
			collector: collector.NewDeploymentCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedDeployments,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.Deployment,
		},
		{
			collector: collector.NewStatefulSetCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedStatefulSets,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.StatefulSet,
		},
		{
			collector: collector.NewDaemonSetCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedDaemonSets,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.DaemonSet,
		},
		{
			collector: collector.NewNamespaceCollector(
				r.K8sClient,
				config.ExcludedNamespaces,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.Namespace,
		},
		{
			collector: collector.NewReplicationControllerCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedReplicationControllers,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.ReplicationController,
		},
		{
			collector: collector.NewIngressCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedIngresses,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.Ingress,
		},
		{
			collector: collector.NewIngressClassCollector(
				r.K8sClient,
				config.ExcludedIngressClasses,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.IngressClass,
		},
		{
			collector: collector.NewPersistentVolumeClaimCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedPVCs,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.PersistentVolumeClaim,
		},
		{
			collector: collector.NewPersistentVolumeClaimMetricsCollector(
				r.K8sClient,
				collector.PersistentVolumeClaimMetricsCollectorConfig{
					UpdateInterval: config.UpdateInterval,
				},
				config.TargetNamespaces,
				config.ExcludedPVCs,
				collector.DefaultMaxBatchSize,
				config.UpdateInterval,
				logger,
				r.TelemetryMetrics,
				r.TelemetryLogger,
			),
			name: collector.PersistentVolumeClaimMetrics,
		},

		{
			collector: collector.NewEventCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedEvents,
				10,
				10*time.Minute,
				400,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.Event,
		},
		{
			collector: collector.NewServiceCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedServices,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.Service,
		},
		{
			collector: collector.NewJobCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedJobs,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.Job,
		},
		{
			collector: collector.NewNetworkPolicyCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedNetworkPolicies,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.NetworkPolicy,
		},
		{
			collector: collector.NewCronJobCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedCronJobs,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.CronJob,
		},
		{
			collector: collector.NewContainerResourceCollector(
				r.K8sClient,
				metricsClient,
				collector.ContainerResourceCollectorConfig{
					UpdateInterval:    config.UpdateInterval,
					DisableGPUMetrics: config.DisableGPUMetrics,
				},
				config.TargetNamespaces,
				config.ExcludedPods,
				collector.DefaultMaxBatchSize,
				config.UpdateInterval,
				logger,
				r.TelemetryMetrics,
				r.TelemetryLogger,
			),
			name: collector.ContainerResource,
		},
		{
			collector: collector.NewNodeCollector(
				r.K8sClient,
				metricsClient,
				collector.NodeCollectorConfig{
					UpdateInterval:               config.UpdateInterval,
					DisableGPUMetrics:            config.DisableGPUMetrics,
					MaxConcurrentNodeCollections: config.NodeMetricsConcurrency,
					NodemonRequestTimeout:        config.NodemonRequestTimeout,
					KubeletFallbackTimeout:       config.KubeletFallbackTimeout,
				},
				config.ExcludedNodes,
				collector.DefaultMaxBatchSize,
				config.UpdateInterval,
				logger,
				r.TelemetryMetrics,
				r.TelemetryLogger,
			),
			name: collector.Node,
		},
		{
			collector: collector.NewRoleCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedRoles,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.Role,
		},
		{
			collector: collector.NewRoleBindingCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedRoleBindings,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.RoleBinding,
		},
		{
			collector: collector.NewClusterRoleCollector(
				r.K8sClient,
				config.ExcludedClusterRoles,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.ClusterRole,
		},
		{
			collector: collector.NewClusterRoleBindingCollector(
				r.K8sClient,
				config.ExcludedClusterRoleBindings,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.ClusterRoleBinding,
		},
		{
			collector: collector.NewHorizontalPodAutoscalerCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedHPAs,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.HorizontalPodAutoscaler,
		},
		{
			collector: collector.NewVerticalPodAutoscalerCollector(
				r.DynamicClient,
				config.TargetNamespaces,
				config.ExcludedVPAs,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.VerticalPodAutoscaler,
		},
		{
			collector: collector.NewPodDisruptionBudgetCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedPDBs,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.PodDisruptionBudget,
		},
		{
			collector: collector.NewStorageClassCollector(
				r.K8sClient,
				config.ExcludedStorageClasses,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.StorageClass,
		},
		{
			collector: collector.NewReplicaSetCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedReplicaSet,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.ReplicaSet,
		},
		{
			collector: collector.NewCSINodeCollector(
				r.K8sClient,
				config.ExcludedCSINodes,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.CSINode,
		},
		{
			collector: collector.NewKarpenterCollector(
				r.DynamicClient,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.Karpenter,
			factory: func() collector.ResourceCollector {
				return collector.NewKarpenterCollector(
					r.DynamicClient,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			collector: collector.NewKarpenterSettingsCollector(
				r.DynamicClient,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.KarpenterSettings,
			factory: func() collector.ResourceCollector {
				return collector.NewKarpenterSettingsCollector(
					r.DynamicClient,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			collector: collector.NewDatadogCollector(
				r.DynamicClient,
				config.TargetNamespaces,
				config.ExcludedDatadogReplicaSets,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.Datadog,
			factory: func() collector.ResourceCollector {
				return collector.NewDatadogCollector(
					r.DynamicClient,
					config.TargetNamespaces,
					config.ExcludedDatadogReplicaSets,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			collector: collector.NewArgoRolloutsCollector(
				r.DynamicClient,
				config.TargetNamespaces,
				config.ExcludedArgoRollouts,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.ArgoRollouts,
			factory: func() collector.ResourceCollector {
				return collector.NewArgoRolloutsCollector(
					r.DynamicClient,
					config.TargetNamespaces,
					config.ExcludedArgoRollouts,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			collector: collector.NewCRDCollector(
				r.ApiExtensions,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.CustomResourceDefinition,
		},
		{
			collector: collector.NewScaledJobCollector(
				r.KEDAClient,
				config.TargetNamespaces,
				config.ExcludedKedaScaledJobs,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.KedaScaledJob,
			factory: func() collector.ResourceCollector {
				return collector.NewScaledJobCollector(
					r.KEDAClient,
					config.TargetNamespaces,
					config.ExcludedKedaScaledJobs,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			collector: collector.NewScaledObjectCollector(
				r.KEDAClient,
				config.TargetNamespaces,
				config.ExcludedKedaScaledObjects,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.KedaScaledObject,
			factory: func() collector.ResourceCollector {
				return collector.NewScaledObjectCollector(
					r.KEDAClient,
					config.TargetNamespaces,
					config.ExcludedKedaScaledObjects,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			// KedaScalerMetrics scrapes the KEDA operator /metrics endpoint and
			// forwards per-trigger scaler values directly to dakr via
			// SendScalerMetrics.  IsAvailable returns false when the endpoint is
			// unreachable so the collector is silently skipped on non-KEDA clusters.
			collector: collector.NewKedaScalerMetricsCollector(
				collector.KedaScalerMetricsConfig{Endpoint: config.KEDAMetricsEndpoint},
				r.KEDAClient,
				r.DakrClient,
				logger,
				r.TelemetryLogger,
			),
			name: collector.KedaScalerMetrics,
			factory: func() collector.ResourceCollector {
				return collector.NewKedaScalerMetricsCollector(
					collector.KedaScalerMetricsConfig{Endpoint: config.KEDAMetricsEndpoint},
					r.KEDAClient,
					r.DakrClient,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			collector: snap.NewClusterSnapshotter(
				r.K8sClient,
				r.KEDAClient,
				r.DynamicClient,
				r.MetadataClient,
				config.ClusterSnapshotInterval,
				r.Sender,
				r.CollectionManager,
				config.TargetNamespaces,
				config.ExcludedPods,
				config.ExcludedNodes,
				logger,
			),
			name: collector.ClusterSnapshot,
		},
		{
			collector: collector.NewCSIDriverCollector(
				r.K8sClient,
				config.ExcludedCSIDrivers,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.CSIDriver,
		},
		{
			collector: collector.NewCSIStorageCapacityCollector(
				r.K8sClient,
				config.TargetNamespaces,
				config.ExcludedCSIStorageCapacities,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.CSIStorageCapacity,
		},
		{
			collector: collector.NewVolumeAttachmentCollector(
				r.K8sClient,
				config.ExcludedVolumeAttachments,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.VolumeAttachment,
		},
		{
			collector: collector.NewRuntimeClassCollector(
				r.K8sClient,
				config.ExcludedRuntimeClasses,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.RuntimeClass,
		},
		{
			collector: collector.NewKubeflowNotebookCollector(
				r.DynamicClient,
				config.TargetNamespaces,
				config.ExcludedKubeflowNotebooks,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.KubeflowNotebook,
			factory: func() collector.ResourceCollector {
				return collector.NewKubeflowNotebookCollector(
					r.DynamicClient,
					config.TargetNamespaces,
					config.ExcludedKubeflowNotebooks,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			collector: collector.NewVolcanoJobCollector(
				r.DynamicClient,
				config.TargetNamespaces,
				config.ExcludedVolcanoJobs,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.VolcanoJob,
			factory: func() collector.ResourceCollector {
				return collector.NewVolcanoJobCollector(
					r.DynamicClient,
					config.TargetNamespaces,
					config.ExcludedVolcanoJobs,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			collector: collector.NewSparkApplicationCollector(
				r.DynamicClient,
				config.TargetNamespaces,
				config.ExcludedSparkApplications,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.SparkApplication,
			factory: func() collector.ResourceCollector {
				return collector.NewSparkApplicationCollector(
					r.DynamicClient,
					config.TargetNamespaces,
					config.ExcludedSparkApplications,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			collector: collector.NewScheduledSparkApplicationCollector(
				r.DynamicClient,
				config.TargetNamespaces,
				config.ExcludedScheduledSparkApplications,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.ScheduledSparkApplication,
			factory: func() collector.ResourceCollector {
				return collector.NewScheduledSparkApplicationCollector(
					r.DynamicClient,
					config.TargetNamespaces,
					config.ExcludedScheduledSparkApplications,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		// WorkloadRecommendation collector for syncing in-cluster recommendations back to control plane
		{
			collector: collector.NewWorkloadRecommendationCollector(
				r.DynamicClient,
				config.TargetNamespaces,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.WorkloadRecommendation,
			factory: func() collector.ResourceCollector {
				return collector.NewWorkloadRecommendationCollector(
					r.DynamicClient,
					config.TargetNamespaces,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		// WorkloadRule collector for syncing OOM events back to control plane
		{
			collector: collector.NewWorkloadRuleCollector(
				r.DynamicClient,
				config.TargetNamespaces,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.WorkloadRule,
			factory: func() collector.ResourceCollector {
				return collector.NewWorkloadRuleCollector(
					r.DynamicClient,
					config.TargetNamespaces,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		// WorkloadOptimizationPolicy CRs (cluster-scoped, so no namespace filter)
		{
			collector: collector.NewWorkloadOptimizationPolicyCollector(
				r.DynamicClient,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.WorkloadOptimizationPolicy,
			factory: func() collector.ResourceCollector {
				return collector.NewWorkloadOptimizationPolicyCollector(
					r.DynamicClient,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			collector: collector.NewCNPGCollector(
				r.DynamicClient,
				config.TargetNamespaces,
				config.ExcludedCNPGClusters,
				collector.DefaultMaxBatchSize,
				config.UpdateInterval,
				logger,
				r.TelemetryLogger,
			),
			name: collector.CNPGCluster,
		},
		{
			// factory is set: the Cursor worker-pool CRD can be installed after zxporter.
			collector: collector.NewWorkerDeploymentCollector(
				r.DynamicClient,
				config.TargetNamespaces,
				config.ExcludedWorkerDeployments,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.WorkerDeployment,
			factory: func() collector.ResourceCollector {
				return collector.NewWorkerDeploymentCollector(
					r.DynamicClient,
					config.TargetNamespaces,
					config.ExcludedWorkerDeployments,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			// factory is set: the Argo Workflows CRDs can be installed after zxporter.
			collector: collector.NewCronWorkflowCollector(
				r.DynamicClient,
				config.TargetNamespaces,
				config.ExcludedCronWorkflows,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.CronWorkflow,
			factory: func() collector.ResourceCollector {
				return collector.NewCronWorkflowCollector(
					r.DynamicClient,
					config.TargetNamespaces,
					config.ExcludedCronWorkflows,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			// factory is set: the Argo Workflows CRDs can be installed after zxporter.
			collector: collector.NewArgoWorkflowCollector(
				r.DynamicClient,
				config.TargetNamespaces,
				config.ExcludedCronWorkflows,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.ArgoWorkflow,
			factory: func() collector.ResourceCollector {
				return collector.NewArgoWorkflowCollector(
					r.DynamicClient,
					config.TargetNamespaces,
					config.ExcludedCronWorkflows,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			// factory is set: Argo CD is frequently installed after zxporter, so
			// the CRD can be absent at startup and appear later.
			collector: collector.NewArgoCDApplicationCollector(
				r.DynamicClient,
				config.TargetNamespaces,
				config.ExcludedArgoCDApplications,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.ArgoCDApplication,
			factory: func() collector.ResourceCollector {
				return collector.NewArgoCDApplicationCollector(
					r.DynamicClient,
					config.TargetNamespaces,
					config.ExcludedArgoCDApplications,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			collector: collector.NewArgoCDApplicationSetCollector(
				r.DynamicClient,
				config.TargetNamespaces,
				config.ExcludedArgoCDApplicationSets,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.ArgoCDApplicationSet,
			factory: func() collector.ResourceCollector {
				return collector.NewArgoCDApplicationSetCollector(
					r.DynamicClient,
					config.TargetNamespaces,
					config.ExcludedArgoCDApplicationSets,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		// FluxCD GitOps kinds. factory is set for every one of them: like Argo
		// CD, Flux (and especially the Flux Operator and image automation
		// controllers, which are optional add-ons) is frequently installed
		// after zxporter, so the CRD can be absent at startup and appear
		// later. All eighteen share FluxResourceCollector -- see its doc
		// comment for why a generic collector replaces per-kind files here.
		{
			collector: collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxGitRepositoryGVR, collector.FluxGitRepository, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FluxGitRepository,
			factory: func() collector.ResourceCollector {
				return collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxGitRepositoryGVR, collector.FluxGitRepository, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxOCIRepositoryGVR, collector.FluxOCIRepository, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FluxOCIRepository,
			factory: func() collector.ResourceCollector {
				return collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxOCIRepositoryGVR, collector.FluxOCIRepository, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxHelmRepositoryGVR, collector.FluxHelmRepository, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FluxHelmRepository,
			factory: func() collector.ResourceCollector {
				return collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxHelmRepositoryGVR, collector.FluxHelmRepository, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxHelmChartGVR, collector.FluxHelmChart, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FluxHelmChart,
			factory: func() collector.ResourceCollector {
				return collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxHelmChartGVR, collector.FluxHelmChart, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxBucketGVR, collector.FluxBucket, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FluxBucket,
			factory: func() collector.ResourceCollector {
				return collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxBucketGVR, collector.FluxBucket, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxKustomizationGVR, collector.FluxKustomization, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FluxKustomization,
			factory: func() collector.ResourceCollector {
				return collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxKustomizationGVR, collector.FluxKustomization, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxHelmReleaseGVR, collector.FluxHelmRelease, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FluxHelmRelease,
			factory: func() collector.ResourceCollector {
				return collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxHelmReleaseGVR, collector.FluxHelmRelease, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxExternalArtifactGVR, collector.FluxExternalArtifact, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FluxExternalArtifact,
			factory: func() collector.ResourceCollector {
				return collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxExternalArtifactGVR, collector.FluxExternalArtifact, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxAlertGVR, collector.FluxAlert, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FluxAlert,
			factory: func() collector.ResourceCollector {
				return collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxAlertGVR, collector.FluxAlert, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxProviderGVR, collector.FluxProvider, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FluxProvider,
			factory: func() collector.ResourceCollector {
				return collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxProviderGVR, collector.FluxProvider, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxReceiverGVR, collector.FluxReceiver, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FluxReceiver,
			factory: func() collector.ResourceCollector {
				return collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxReceiverGVR, collector.FluxReceiver, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxInstanceGVR, collector.FluxInstance, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FluxInstance,
			factory: func() collector.ResourceCollector {
				return collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxInstanceGVR, collector.FluxInstance, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxReportGVR, collector.FluxReport, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FluxReport,
			factory: func() collector.ResourceCollector {
				return collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxReportGVR, collector.FluxReport, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxResourceSetInputProviderGVR, collector.FluxResourceSetInputProvider, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FluxResourceSetInputProvider,
			factory: func() collector.ResourceCollector {
				return collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxResourceSetInputProviderGVR, collector.FluxResourceSetInputProvider, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxResourceSetGVR, collector.FluxResourceSet, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FluxResourceSet,
			factory: func() collector.ResourceCollector {
				return collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxResourceSetGVR, collector.FluxResourceSet, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxImageRepositoryGVR, collector.FluxImageRepository, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FluxImageRepository,
			factory: func() collector.ResourceCollector {
				return collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxImageRepositoryGVR, collector.FluxImageRepository, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxImagePolicyGVR, collector.FluxImagePolicy, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FluxImagePolicy,
			factory: func() collector.ResourceCollector {
				return collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxImagePolicyGVR, collector.FluxImagePolicy, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxImageUpdateAutomationGVR, collector.FluxImageUpdateAutomation, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FluxImageUpdateAutomation,
			factory: func() collector.ResourceCollector {
				return collector.NewFluxResourceCollector(r.DynamicClient, collector.FluxImageUpdateAutomationGVR, collector.FluxImageUpdateAutomation, config.TargetNamespaces, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		// Flagger progressive-delivery kinds. factory is set for all three:
		// Flagger is an optional add-on, so its CRDs are frequently absent at
		// startup and appear later. All three share FlaggerResourceCollector --
		// see its doc comment for why one generic collector replaces three
		// per-kind files here.
		{
			collector: collector.NewFlaggerResourceCollector(r.DynamicClient, collector.FlaggerCanaryGVR, collector.FlaggerCanary, config.TargetNamespaces, config.ExcludedFlaggerCanaries, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FlaggerCanary,
			factory: func() collector.ResourceCollector {
				return collector.NewFlaggerResourceCollector(r.DynamicClient, collector.FlaggerCanaryGVR, collector.FlaggerCanary, config.TargetNamespaces, config.ExcludedFlaggerCanaries, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFlaggerResourceCollector(r.DynamicClient, collector.FlaggerMetricTemplateGVR, collector.FlaggerMetricTemplate, config.TargetNamespaces, config.ExcludedFlaggerMetricTemplates, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FlaggerMetricTemplate,
			factory: func() collector.ResourceCollector {
				return collector.NewFlaggerResourceCollector(r.DynamicClient, collector.FlaggerMetricTemplateGVR, collector.FlaggerMetricTemplate, config.TargetNamespaces, config.ExcludedFlaggerMetricTemplates, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewFlaggerResourceCollector(r.DynamicClient, collector.FlaggerAlertProviderGVR, collector.FlaggerAlertProvider, config.TargetNamespaces, config.ExcludedFlaggerAlertProviders, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger),
			name:      collector.FlaggerAlertProvider,
			factory: func() collector.ResourceCollector {
				return collector.NewFlaggerResourceCollector(r.DynamicClient, collector.FlaggerAlertProviderGVR, collector.FlaggerAlertProvider, config.TargetNamespaces, config.ExcludedFlaggerAlertProviders, collector.DefaultMaxBatchSize, collector.DefaultMaxBatchTime, logger, r.TelemetryLogger)
			},
		},
		{
			collector: collector.NewKyvernoPolicyCollector(
				r.DynamicClient,
				r.DiscoveryClient,
				config.TargetNamespaces,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.KyvernoPolicy,
			factory: func() collector.ResourceCollector {
				return collector.NewKyvernoPolicyCollector(
					r.DynamicClient,
					r.DiscoveryClient,
					config.TargetNamespaces,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			collector: collector.NewKyvernoPolicyReportCollector(
				r.DynamicClient,
				config.TargetNamespaces,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.KyvernoPolicyReport,
			factory: func() collector.ResourceCollector {
				return collector.NewKyvernoPolicyReportCollector(
					r.DynamicClient,
					config.TargetNamespaces,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			collector: collector.NewGatekeeperConstraintTemplateCollector(
				r.DynamicClient,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.GatekeeperConstraintTemplate,
			factory: func() collector.ResourceCollector {
				return collector.NewGatekeeperConstraintTemplateCollector(
					r.DynamicClient,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			collector: collector.NewGatekeeperConstraintCollector(
				r.DynamicClient,
				r.DiscoveryClient,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.GatekeeperConstraint,
			factory: func() collector.ResourceCollector {
				return collector.NewGatekeeperConstraintCollector(
					r.DynamicClient,
					r.DiscoveryClient,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			collector: collector.NewExternalResourceCollector(
				r.DynamicClient,
				r.DiscoveryClient,
				config.TargetNamespaces,
				config.ExcludedNamespaces,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.ExternalResource,
			factory: func() collector.ResourceCollector {
				return collector.NewExternalResourceCollector(
					r.DynamicClient,
					r.DiscoveryClient,
					config.TargetNamespaces,
					config.ExcludedNamespaces,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			collector: collector.NewSchedulerMetricsCollector(
				r.K8sClient,
				collector.NewSchedulerMetricsHTTPClientOrFailing(logger),
				config.SchedulerMetricsScrapeInterval,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.SchedulerPlacementMetric,
			factory: func() collector.ResourceCollector {
				return collector.NewSchedulerMetricsCollector(
					r.K8sClient,
					collector.NewSchedulerMetricsHTTPClientOrFailing(logger),
					config.SchedulerMetricsScrapeInterval,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			},
		},
		{
			collector: collector.NewMigPartedConfigCollector(
				r.K8sClient,
				config.MigPartedConfigMapName,
				config.MigPartedConfigMapNamespace,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.MigPartedConfig,
		},
		{
			collector: collector.NewClusterAutoscalerStatusCollector(
				r.K8sClient,
				collector.DefaultMaxBatchSize,
				collector.DefaultMaxBatchTime,
				logger,
				r.TelemetryLogger,
			),
			name: collector.ClusterAutoscalerStatus,
		},
	}
	if custom, enabled := r.newCustomConfigMapCollector(logger, config); enabled {
		specs = append(specs, resourceCollectorSpec{collector: custom, name: collector.CustomConfigMap})
	}
	return specs
}

// newCustomConfigMapCollector builds the collector of user-selected ConfigMaps.
// It reports false, and the caller registers nothing, when there are no rules or
// when they do not parse: a rule nobody can read must not collect anything, and
// must not stop the other collectors either.
func (r *CollectionPolicyReconciler) newCustomConfigMapCollector(
	logger logr.Logger,
	config *PolicyConfig,
) (*collector.CustomConfigMapCollector, bool) {
	rules, err := collector.ParseCustomConfigMapRules(config.CustomConfigMapRules, podNamespace())
	if err != nil {
		logger.Error(err, "Invalid CUSTOM_CONFIGMAPS, collecting no custom ConfigMaps")
		return nil, false
	}
	if rules.Empty() {
		return nil, false
	}
	return collector.NewCustomConfigMapCollector(
		r.K8sClient,
		r.MetadataClient,
		rules,
		collector.DefaultMaxBatchSize,
		collector.DefaultMaxBatchTime,
		logger,
		r.TelemetryLogger,
	), true
}

// envVarCollectionDisabled maps the CollectionPolicy envVarCollection value to
// PolicyConfig.DisableEnvVarCollection. The value was validated when the spec
// was loaded (util.LoadCollectionPolicySpecFromEnv, the CRD enum), but the env
// loader hands an invalid value through alongside its error, which Reconcile
// only logs. An unrecognised value therefore reads as disabled: it withholds
// data rather than sending it.
func envVarCollectionDisabled(value string) bool {
	disabled, err := collector.ParseEnvVarCollection(value)
	return disabled || err != nil
}

// markEnvVarStripping returns resources with StripEnvVars set on every item
// when env var collection is disabled, and resources unchanged otherwise. It
// copies the slice rather than writing into the one the collector handed over,
// which processCollectedResources still reads afterwards for the MPA broadcast.
func (r *CollectionPolicyReconciler) markEnvVarStripping(
	resources []collector.CollectedResource,
) []collector.CollectedResource {
	if !r.stripEnvVars.Load() {
		return resources
	}
	marked := make([]collector.CollectedResource, len(resources))
	for i, res := range resources {
		res.StripEnvVars = true
		marked[i] = res
	}
	return marked
}

// processCollectedResources reads from collection channel and forwards to sender
func (r *CollectionPolicyReconciler) processCollectedResources(
	ctx context.Context,
	logger logr.Logger,
) {
	logger.Info("Starting to process collected resources")

	resourceChan := r.CollectionManager.GetCombinedChannel()

	for {
		select {
		case <-ctx.Done():
			logger.Info("Context done, stopping processor")
			return
		case resources, ok := <-resourceChan:
			if !ok {
				logger.Info("Resource channel closed, stopping processor")
				return
			}

			if len(resources) == 0 {
				logger.Info("Empty list of resources")
				continue
			}

			// Send the raw resource directly to Dakr
			if _, err := r.Sender.SendBatch(
				ctx, r.markEnvVarStripping(resources), resources[0].ResourceType,
			); err != nil {
				r.TelemetryLogger.Report(
					gen.LogLevel_LOG_LEVEL_ERROR,
					"CollectionPolicyReconciler_processCollectedResources",
					"Failed to send resource to Dakr",
					err,
					map[string]string{
						"resources_count":  fmt.Sprintf("%v", len(resources)),
						"zxporter_version": version.Get().String(),
					},
				)
				logger.Error(err, "Failed to send resource to Dakr",
					"resourcesCount", len(resources),
					"resourceType", resources[0].ResourceType)
			} else {
				// Update metrics for the number of resources processed
				r.TelemetryMetrics.MessagesSent.WithLabelValues(
					resources[0].ResourceType.String()).Add(float64(len(resources)))
			}

			// Broadcast to MPA subscribers if it's container metrics
			if r.MpaServer != nil && len(resources) > 0 &&
				resources[0].ResourceType == collector.ContainerResource {
				for _, res := range resources {
					if metrics, ok := res.Object.(*collector.ContainerMetricsSnapshot); ok {
						r.MpaServer.PublishMetrics(metrics, res.Timestamp)
					}
				}
			}
		}
	}
}

// Add this method to the CollectionPolicyReconciler to handle disabled collectors changes
func (r *CollectionPolicyReconciler) handleDisabledCollectorsChange(
	ctx context.Context,
	logger logr.Logger,
	oldConfig, newConfig *PolicyConfig,
) error {
	// Create maps for quick lookups
	oldDisabled := make(map[string]bool)
	newDisabled := make(map[string]bool)

	for _, collector := range oldConfig.DisabledCollectors {
		oldDisabled[collector] = true
	}

	for _, collector := range newConfig.DisabledCollectors {
		newDisabled[collector] = true
	}

	// Get all collector types currently registered
	currentCollectors := r.CollectionManager.GetCollectorTypes()

	// Find collectors that need to be deregistered (they were enabled before but now are disabled)
	for _, collectorType := range currentCollectors {
		if newDisabled[collectorType] && !oldDisabled[collectorType] {
			logger.Info("Deregistering newly disabled collector", "type", collectorType)
			if err := r.CollectionManager.DeregisterCollector(collectorType); err != nil {
				logger.Error(err, "Failed to deregister collector", "type", collectorType)
				r.TelemetryLogger.Report(
					gen.LogLevel_LOG_LEVEL_ERROR,
					"CollectionPolicyReconciler_handleDisabledCollectorsChange",
					"Failed to deregister collector",
					err,
					map[string]string{
						"collector_type":   fmt.Sprintf("%v", collectorType),
						"zxporter_version": version.Get().String(),
					},
				)
				// Continue with other collectors even if one fails
			}
		}
	}

	// Find collectors that need to be registered (they were disabled before but now are enabled)
	clientConfig := ctrl.GetConfigOrDie()
	metricsClient, err := metricsv1.NewForConfig(clientConfig)
	if err != nil {
		r.TelemetryLogger.Report(
			gen.LogLevel_LOG_LEVEL_ERROR,
			"CollectionPolicyReconciler_handleDisabledCollectorsChange",
			"Failed to create metrics client for newly enabled collectors",
			err,
			map[string]string{
				"client_config":    fmt.Sprintf("%v", clientConfig),
				"zxporter_version": version.Get().String(),
			},
		)
		logger.Error(err, "Failed to create metrics client for newly enabled collectors")
	}

	for _, collectorType := range oldConfig.DisabledCollectors {
		// If it was disabled before but not now
		if !newDisabled[collectorType] {
			logger.Info("Registering newly enabled collector", "type", collectorType)

			// Create the collector based on type
			var replacedCollector collector.ResourceCollector

			switch collectorType {
			//////////////////////////////////////////////////////////////////////////////////
			/// Namespaced resources
			//////////////////////////////////////////////////////////////////////////////////
			case "pod":
				replacedCollector = collector.NewPodCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedPods,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "deployment":
				replacedCollector = collector.NewDeploymentCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedDeployments,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "stateful_set":
				replacedCollector = collector.NewStatefulSetCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedStatefulSets,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "replica_set":
				replacedCollector = collector.NewReplicaSetCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedReplicaSet,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "daemon_set":
				replacedCollector = collector.NewDaemonSetCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedDaemonSets,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "service":
				replacedCollector = collector.NewServiceCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedServices,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "container_resource":
				replacedCollector = collector.NewContainerResourceCollector(
					r.K8sClient,
					metricsClient,
					collector.ContainerResourceCollectorConfig{
						UpdateInterval:    newConfig.UpdateInterval,
						DisableGPUMetrics: newConfig.DisableGPUMetrics,
					},
					newConfig.TargetNamespaces,
					newConfig.ExcludedPods,
					collector.DefaultMaxBatchSize,
					newConfig.UpdateInterval,
					logger,
					r.TelemetryMetrics,
					r.TelemetryLogger,
				)
			case "persistent_volume_claim":
				replacedCollector = collector.NewPersistentVolumeClaimCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedPVCs,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "pvc_metrics":
				replacedCollector = collector.NewPersistentVolumeClaimMetricsCollector(
					r.K8sClient,
					collector.PersistentVolumeClaimMetricsCollectorConfig{
						UpdateInterval: newConfig.UpdateInterval,
					},
					newConfig.TargetNamespaces,
					newConfig.ExcludedPVCs,
					collector.DefaultMaxBatchSize,
					newConfig.UpdateInterval,
					logger,
					r.TelemetryMetrics,
					r.TelemetryLogger,
				)
			case "event":
				replacedCollector = collector.NewEventCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedEvents,
					10,
					10*time.Minute,
					400,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "job":
				replacedCollector = collector.NewJobCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedJobs,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "cron_job":
				replacedCollector = collector.NewCronJobCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedCronJobs,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "replication_controller":
				replacedCollector = collector.NewReplicationControllerCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedReplicationControllers,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "ingress":
				replacedCollector = collector.NewIngressCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedIngresses,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "network_policy":
				replacedCollector = collector.NewNetworkPolicyCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedNetworkPolicies,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "endpoints":
				replacedCollector = collector.NewEndpointCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedEndpoints,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "service_account":
				replacedCollector = collector.NewServiceAccountCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedServiceAccounts,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "limit_range":
				replacedCollector = collector.NewLimitRangeCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedLimitRanges,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "resource_quota":
				replacedCollector = collector.NewResourceQuotaCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedResourceQuotas,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "horizontal_pod_autoscaler":
				replacedCollector = collector.NewHorizontalPodAutoscalerCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedHPAs,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "vertical_pod_autoscaler":
				replacedCollector = collector.NewVerticalPodAutoscalerCollector(
					r.DynamicClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedVPAs,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "role":
				replacedCollector = collector.NewRoleCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedRoles,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "role_binding":
				replacedCollector = collector.NewRoleBindingCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedRoleBindings,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "pod_disruption_budget":
				replacedCollector = collector.NewPodDisruptionBudgetCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedPDBs,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "datadog":
				replacedCollector = collector.NewDatadogCollector(
					r.DynamicClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedDatadogReplicaSets,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "argo_rollouts":
				replacedCollector = collector.NewArgoRolloutsCollector(
					r.DynamicClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedArgoRollouts,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			//////////////////////////////////////////////////////////////////////////////////
			/// Cluster wide resources
			//////////////////////////////////////////////////////////////////////////////////
			case "node":
				replacedCollector = collector.NewNodeCollector(
					r.K8sClient,
					metricsClient,
					collector.NodeCollectorConfig{
						UpdateInterval:               newConfig.UpdateInterval,
						DisableGPUMetrics:            newConfig.DisableGPUMetrics,
						MaxConcurrentNodeCollections: newConfig.NodeMetricsConcurrency,
						NodemonRequestTimeout:        newConfig.NodemonRequestTimeout,
						KubeletFallbackTimeout:       newConfig.KubeletFallbackTimeout,
					},
					newConfig.ExcludedNodes,
					collector.DefaultMaxBatchSize,
					newConfig.UpdateInterval,
					logger,
					r.TelemetryMetrics,
					r.TelemetryLogger,
				)
			case "persistent_volume":
				replacedCollector = collector.NewPersistentVolumeCollector(
					r.K8sClient,
					newConfig.ExcludedPVs,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "ingress_class":
				replacedCollector = collector.NewIngressClassCollector(
					r.K8sClient,
					newConfig.ExcludedIngressClasses,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "cluster_role":
				replacedCollector = collector.NewClusterRoleCollector(
					r.K8sClient,
					newConfig.ExcludedClusterRoles,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "cluster_role_binding":
				replacedCollector = collector.NewClusterRoleBindingCollector(
					r.K8sClient,
					newConfig.ExcludedClusterRoleBindings,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "storage_class":
				replacedCollector = collector.NewStorageClassCollector(
					r.K8sClient,
					newConfig.ExcludedStorageClasses,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "namespace":
				replacedCollector = collector.NewNamespaceCollector(
					r.K8sClient,
					newConfig.ExcludedNamespaces,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "csi_node":
				replacedCollector = collector.NewCSINodeCollector(
					r.K8sClient,
					newConfig.ExcludedCSINodes,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "karpenter":
				replacedCollector = collector.NewKarpenterCollector(
					r.DynamicClient,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "karpenter-settings":
				replacedCollector = collector.NewKarpenterSettingsCollector(
					r.DynamicClient,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "kyverno_policy":
				replacedCollector = collector.NewKyvernoPolicyCollector(
					r.DynamicClient,
					r.DiscoveryClient,
					newConfig.TargetNamespaces,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "kyverno_policy_report":
				replacedCollector = collector.NewKyvernoPolicyReportCollector(
					r.DynamicClient,
					newConfig.TargetNamespaces,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "gatekeeper_constraint_template":
				replacedCollector = collector.NewGatekeeperConstraintTemplateCollector(
					r.DynamicClient,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "gatekeeper_constraint":
				replacedCollector = collector.NewGatekeeperConstraintCollector(
					r.DynamicClient,
					r.DiscoveryClient,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "external_resource":
				replacedCollector = collector.NewExternalResourceCollector(
					r.DynamicClient,
					r.DiscoveryClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedNamespaces,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case collector.CustomConfigMap.String():
				custom, enabled := r.newCustomConfigMapCollector(logger, newConfig)
				if !enabled {
					continue
				}
				replacedCollector = custom
			case "mig_parted_config":
				replacedCollector = collector.NewMigPartedConfigCollector(
					r.K8sClient,
					newConfig.MigPartedConfigMapName,
					newConfig.MigPartedConfigMapNamespace,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "cluster_autoscaler_status":
				replacedCollector = collector.NewClusterAutoscalerStatusCollector(
					r.K8sClient,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "custom_resource_definition":
				replacedCollector = collector.NewCRDCollector(
					r.ApiExtensions,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "keda_scaled_job":
				replacedCollector = collector.NewScaledJobCollector(
					r.KEDAClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedKedaScaledJobs,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "keda_scaled_object":
				replacedCollector = collector.NewScaledObjectCollector(
					r.KEDAClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedKedaScaledObjects,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "cluster_snapshot":
				replacedCollector = snap.NewClusterSnapshotter(
					r.K8sClient,
					r.KEDAClient,
					r.DynamicClient,
					r.MetadataClient,
					newConfig.ClusterSnapshotInterval,
					r.Sender,
					r.CollectionManager,
					newConfig.TargetNamespaces,
					newConfig.ExcludedPods,
					newConfig.ExcludedNodes,
					logger,
				)
			case "csi_driver":
				replacedCollector = collector.NewCSIDriverCollector(
					r.K8sClient,
					newConfig.ExcludedCSIDrivers,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "csi_storage_capacity":
				replacedCollector = collector.NewCSIStorageCapacityCollector(
					r.K8sClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedCSIStorageCapacities,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "volume_attachment":
				replacedCollector = collector.NewVolumeAttachmentCollector(
					r.K8sClient,
					newConfig.ExcludedVolumeAttachments,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "runtime_class":
				replacedCollector = collector.NewRuntimeClassCollector(
					r.K8sClient,
					newConfig.ExcludedRuntimeClasses,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "kubeflow_notebook":
				replacedCollector = collector.NewKubeflowNotebookCollector(
					r.DynamicClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedKubeflowNotebooks,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "volcano_job":
				replacedCollector = collector.NewVolcanoJobCollector(
					r.DynamicClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedVolcanoJobs,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "spark_application":
				replacedCollector = collector.NewSparkApplicationCollector(
					r.DynamicClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedSparkApplications,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "scheduled_spark_application":
				replacedCollector = collector.NewScheduledSparkApplicationCollector(
					r.DynamicClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedScheduledSparkApplications,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case "cnpg_cluster":
				replacedCollector = collector.NewCNPGCollector(
					r.DynamicClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedCNPGClusters,
					collector.DefaultMaxBatchSize,
					newConfig.UpdateInterval,
					logger,
					r.TelemetryLogger,
				)
			case collector.WorkerDeployment.String():
				replacedCollector = collector.NewWorkerDeploymentCollector(
					r.DynamicClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedWorkerDeployments,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case collector.CronWorkflow.String():
				replacedCollector = collector.NewCronWorkflowCollector(
					r.DynamicClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedCronWorkflows,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case collector.ArgoWorkflow.String():
				replacedCollector = collector.NewArgoWorkflowCollector(
					r.DynamicClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedCronWorkflows,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case collector.ArgoCDApplication.String():
				replacedCollector = collector.NewArgoCDApplicationCollector(
					r.DynamicClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedArgoCDApplications,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case collector.ArgoCDApplicationSet.String():
				replacedCollector = collector.NewArgoCDApplicationSetCollector(
					r.DynamicClient,
					newConfig.TargetNamespaces,
					newConfig.ExcludedArgoCDApplicationSets,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case collector.FlaggerCanary.String():
				replacedCollector = collector.NewFlaggerResourceCollector(
					r.DynamicClient,
					collector.FlaggerCanaryGVR,
					collector.FlaggerCanary,
					newConfig.TargetNamespaces,
					newConfig.ExcludedFlaggerCanaries,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case collector.FlaggerMetricTemplate.String():
				replacedCollector = collector.NewFlaggerResourceCollector(
					r.DynamicClient,
					collector.FlaggerMetricTemplateGVR,
					collector.FlaggerMetricTemplate,
					newConfig.TargetNamespaces,
					newConfig.ExcludedFlaggerMetricTemplates,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			case collector.FlaggerAlertProvider.String():
				replacedCollector = collector.NewFlaggerResourceCollector(
					r.DynamicClient,
					collector.FlaggerAlertProviderGVR,
					collector.FlaggerAlertProvider,
					newConfig.TargetNamespaces,
					newConfig.ExcludedFlaggerAlertProviders,
					collector.DefaultMaxBatchSize,
					collector.DefaultMaxBatchTime,
					logger,
					r.TelemetryLogger,
				)
			default:
				logger.Info("Unknown collector type, skipping", "type", collectorType)
				continue
			}

			// Register and start the collector
			if err := r.CollectionManager.RegisterCollector(replacedCollector); err != nil {
				logger.Error(err, "Failed to register collector", "type", collectorType)
				r.TelemetryLogger.Report(
					gen.LogLevel_LOG_LEVEL_ERROR,
					"CollectionPolicyReconciler_handleDisabledCollectorsChange",
					"Failed to register collector",
					err,
					map[string]string{
						"collector_type":   fmt.Sprintf("%v", collectorType),
						"zxporter_version": version.Get().String(),
					},
				)
				continue
			}

			// Start by the key RegisterCollector stored it under, as retryPendingCollectors does.
			if err := r.CollectionManager.StartCollector(ctx, replacedCollector.GetType()); err != nil {
				logger.Error(err, "Failed to start collector", "type", collectorType)
				r.TelemetryLogger.Report(
					gen.LogLevel_LOG_LEVEL_ERROR,
					"CollectionPolicyReconciler_handleDisabledCollectorsChange",
					"Failed to start collector",
					err,
					map[string]string{
						"collector_type":   fmt.Sprintf("%v", collectorType),
						"zxporter_version": version.Get().String(),
					},
				)
				r.requeueFailedStart(logger, replacedCollector.GetType(), collectorType, metricsClient)
				continue
			}
			r.rewireCollector(collectorType)
		}
	}

	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *CollectionPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Set up basic components
	r.Log = util.NewLogger("controller")
	r.RestartInProgress = false

	// Create a Kubernetes clientset
	config := mgr.GetConfig()
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("failed to create kubernetes clientset: %w", err)
	}
	r.K8sClient = clientset

	// Create a periodic reconciliation instead of watching a CRD
	return ctrl.NewControllerManagedBy(mgr).
		// Instead of watching a CRD, we'll reconcile periodically
		// For(&corev1.ConfigMap{}). // Use a dummy object type like ConfigMap
		WithEventFilter(predicate.Funcs{
			// Return true only for the reconciler's initial sync
			CreateFunc:  func(e event.CreateEvent) bool { return false },
			UpdateFunc:  func(e event.UpdateEvent) bool { return false },
			DeleteFunc:  func(e event.DeleteEvent) bool { return false },
			GenericFunc: func(e event.GenericEvent) bool { return false },
		}).
		Complete(r)
}

// updateHealthStatus reports Prometheus component health if a HealthManager is configured.
func (r *CollectionPolicyReconciler) updateHealthStatus(
	status health.HealthStatus,
	message string,
	metadata map[string]string,
) {
	if r.HealthManager != nil {
		r.HealthManager.UpdateStatus(health.ComponentPrometheus, status, message, metadata)
	}
}
