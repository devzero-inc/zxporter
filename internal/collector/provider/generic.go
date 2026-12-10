package provider

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	providerNameUnknown      = "unknown"
	providerNameAws          = "aws"
	providerNameGcp          = "gcp"
	providerNameAzure        = "azure"
	providerNameOpenstack    = "openstack"
	providerNameDigitalocean = "digitalocean"
	providerNameOracle       = "oci"

	nodeProviderPrefixAws          = "aws://"
	nodeProviderPrefixGcp          = "gce://"
	nodeProviderPrefixAzure        = "azure://"
	nodeProviderPrefixOpenstack    = "openstack://"
	nodeProviderPrefixDigitalocean = "digitalocean://"
	nodeProviderPrefixOracle       = "oci" // example- "providerID": "ocid1.instance.oc1.phx.anyhqljrh2dh5yyc2m22ve6ayias2kh7hbd6v4nhlrtvhrfcm5jyjk44phha"

	awsKubeConfigClusterContextPrefix    = "arn:"
	awsKubeConfigClusterContextDelimiter = "/"
	gcpKubeConfigClusterContextPrefix    = "gke_"
	gcpKubeConfigClusterContextDelimiter = "_"

	// Region labels
	topologyRegionLabel = "topology.kubernetes.io/region"
	// virtualKubeletTypeLabel/Value mark a virtual-kubelet node (Liqo, Azure
	// ACI, Admiralty). It fronts another cluster or a serverless backend, and
	// Liqo copies the provider cluster's region onto it.
	virtualKubeletTypeLabel = "type"
	virtualKubeletTypeValue = "virtual-kubelet"
)

// GenericProvider implements basic cloud provider, cluster name, cluster version and cluster region detection
type GenericProvider struct {
	sync.Mutex

	logger          logr.Logger
	k8sClient       kubernetes.Interface
	kubeContextName string
}

// NewGenericProvider creates a new generic provider
func NewGenericProvider(
	logger logr.Logger,
	k8sClient kubernetes.Interface,
	kubeContextName string,
) *GenericProvider {
	return &GenericProvider{
		logger:          logger.WithName("generic-provider"),
		k8sClient:       k8sClient,
		kubeContextName: kubeContextName,
	}
}

// Name returns the provider name
func (p *GenericProvider) Name() string {
	return "generic"
}

// GetClusterMetadata gathers basic metadata without cloud-specific information
func (p *GenericProvider) GetClusterMetadata(ctx context.Context) (map[string]interface{}, error) {
	p.logger.Info("Collecting generic cluster metadata")

	// Try to determine a cluster name
	clusterName, err := p.discoverClusterName(ctx)
	if err != nil {
		p.logger.Info("Could not determine cluster name", "error", err)
		clusterName = "unknown-cluster"
	}

	// Create basic metadata
	metadata := map[string]interface{}{
		"cluster_name": clusterName,
	}

	infraRegion := ""
	infraProvider := "generic"

	// Get nodes to determine various cloud metadata
	nodes, err := p.k8sClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get nodes to infer cluster metadata %w", err)
	}
	if len(nodes.Items) > 0 {
		// Detect infra provider from node provider IDs
		detectedProvider := p.getProviderFromNodes(nodes.Items)
		if detectedProvider != "" {
			infraProvider = detectedProvider
		}

		if region := regionFromNodes(nodes.Items); region != "" {
			infraRegion = region
		}
	}

	p.logger.Info("Collected generic cluster metadata ",
		" cluster_name:", clusterName,
		" provider:", infraProvider,
		" region:", infraRegion,
	)

	metadata["provider"] = infraProvider
	metadata["region"] = infraRegion

	return metadata, nil
}

// discoverClusterName attempts to determine a cluster name
func (p *GenericProvider) discoverClusterName(ctx context.Context) (string, error) {
	if p.kubeContextName != "" {
		switch {
		case strings.HasPrefix(p.kubeContextName, awsKubeConfigClusterContextPrefix) && len(strings.Split(p.kubeContextName, awsKubeConfigClusterContextDelimiter)) >= 2:
			splits := strings.Split(p.kubeContextName, awsKubeConfigClusterContextDelimiter)
			return splits[len(splits)-1], nil
		case strings.HasPrefix(p.kubeContextName, gcpKubeConfigClusterContextPrefix) && len(strings.Split(p.kubeContextName, gcpKubeConfigClusterContextDelimiter)) >= 2:
			splits := strings.Split(p.kubeContextName, gcpKubeConfigClusterContextDelimiter)
			return splits[len(splits)-1], nil
		default:
			return p.kubeContextName, nil
		}
	}

	// Try to get from kube-system namespace UID
	ns, err := p.k8sClient.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{})
	if err == nil {
		return fmt.Sprintf("cluster-%s", string(ns.UID)[:8]), nil
	}

	return "", fmt.Errorf("could not determine cluster name")
}

// isVirtualKubeletNode reports whether a node is a virtual-kubelet node: no
// machine of this cluster, so its region and provider ID describe whatever is
// behind it.
func isVirtualKubeletNode(node *corev1.Node) bool {
	return node.Labels[virtualKubeletTypeLabel] == virtualKubeletTypeValue
}

// regionFromNodes returns the region label of the first node that is a machine
// of this cluster. A Liqo virtual node carries the peer cluster's region, and
// whichever node lists first must not price the whole cluster in another one.
func regionFromNodes(nodes []corev1.Node) string {
	for i := range nodes {
		if isVirtualKubeletNode(&nodes[i]) {
			continue
		}
		if region, ok := nodes[i].Labels[topologyRegionLabel]; ok {
			return region
		}
	}
	return ""
}

// getProviderFromNodes identifies infrastructure provider from node metadata
func (p *GenericProvider) getProviderFromNodes(nodes []corev1.Node) string {
	if len(nodes) == 0 {
		return providerNameUnknown
	}

	// Check provider IDs for common patterns
	for _, node := range nodes {
		if isVirtualKubeletNode(&node) {
			continue
		}
		providerID := node.Spec.ProviderID

		switch {
		case strings.HasPrefix(providerID, nodeProviderPrefixAws):
			return providerNameAws
		case strings.HasPrefix(providerID, nodeProviderPrefixGcp):
			return providerNameGcp
		case strings.HasPrefix(providerID, nodeProviderPrefixAzure):
			return providerNameAzure
		case strings.HasPrefix(providerID, nodeProviderPrefixOpenstack):
			return providerNameOpenstack
		case strings.HasPrefix(providerID, nodeProviderPrefixDigitalocean):
			return providerNameDigitalocean
		case strings.HasPrefix(providerID, nodeProviderPrefixOracle):
			return providerNameOracle
		}
	}

	return ""
}
