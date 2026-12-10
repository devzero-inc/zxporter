package provider

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A Liqo virtual node carries the peer cluster's region. The cluster region
// comes from a machine of this cluster whatever order the API lists nodes in,
// so the whole cluster is never priced in the peer's region.
func TestRegionFromNodes_SkipsVirtualKubeletNodes(t *testing.T) {
	virtual := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "osu", Labels: map[string]string{
		"type": "virtual-kubelet", "liqo.io/type": "virtual-node", topologyRegionLabel: "us-east-1",
	}}}
	machine := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ip-10-50-13-234", Labels: map[string]string{
		topologyRegionLabel: "us-west-2",
	}}}
	for _, tc := range []struct {
		name  string
		nodes []corev1.Node
		want  string
	}{
		{"virtual node listed first", []corev1.Node{virtual, machine}, "us-west-2"},
		{"machine listed first", []corev1.Node{machine, virtual}, "us-west-2"},
		{"only a virtual node", []corev1.Node{virtual}, ""},
		{"no region label anywhere", []corev1.Node{{}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := regionFromNodes(tc.nodes); got != tc.want {
				t.Errorf("regionFromNodes = %q, want %q", got, tc.want)
			}
		})
	}
}

// An Azure ACI virtual node can carry an azure:// provider ID on a cluster
// running elsewhere; provider detection reads machines only.
func TestGetProviderFromNodes_SkipsVirtualKubeletNodes(t *testing.T) {
	p := &GenericProvider{}
	aci := corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "virtual-node-aci", Labels: map[string]string{"type": "virtual-kubelet"}},
		Spec:       corev1.NodeSpec{ProviderID: nodeProviderPrefixAzure + "/subscriptions/x/virtual-node"},
	}
	ec2 := corev1.Node{Spec: corev1.NodeSpec{ProviderID: nodeProviderPrefixAws + "/us-west-2a/i-0bbde2a5657e9558c"}}
	if got := p.getProviderFromNodes([]corev1.Node{aci, ec2}); got != providerNameAws {
		t.Errorf("getProviderFromNodes = %q, want %q", got, providerNameAws)
	}
}
