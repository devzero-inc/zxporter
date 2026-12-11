package collector

import (
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
)

// The cluster's own Liqo cluster ID lets dakr link two peered clusters of one
// team. It is read from Liqo's ConfigMap as Liqo v1.3 writes it, and is absent
// (never an error) on a cluster without Liqo.
func TestGetLiqoClusterID(t *testing.T) {
	cm := func(ns, id string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: liqoClusterIDConfigMap, Namespace: ns},
			Data:       map[string]string{liqoClusterIDKey: id},
		}
	}
	for _, tc := range []struct {
		name      string
		objects   []runtime.Object
		namespace string // LIQO_NAMESPACE
		want      string
	}{
		{"liqo installed", []runtime.Object{cm("liqo", "mauro-liqo-pdt")}, "", "mauro-liqo-pdt"},
		{"no liqo", nil, "", ""},
		{"installed in another namespace", []runtime.Object{cm("liqo-system", "pdt")}, "liqo-system", "pdt"},
		{"another namespace not configured", []runtime.Object{cm("liqo-system", "pdt")}, "", ""},
		{"blank value", []runtime.Object{cm("liqo", "  ")}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LIQO_NAMESPACE", tc.namespace)
			c := &ClusterCollector{k8sClient: fake.NewSimpleClientset(tc.objects...), logger: logr.Discard()}
			if got := c.getLiqoClusterID(t.Context()); got != tc.want {
				t.Errorf("getLiqoClusterID = %q, want %q", got, tc.want)
			}
		})
	}
}
