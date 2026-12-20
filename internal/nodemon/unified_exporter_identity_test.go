package nodemon

import (
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// TestBuildContainerAndPVCMetrics_PodIdentity covers how a kubelet pod is
// reported: a Liqo remote copy on an edge machine (kubelet sees the remote UID
// in a remapped namespace) is reported as the main-cluster pod, while its
// cAdvisor rows still join on kubelet's own podRef and its cgroup rows on the
// main-cluster identity.
func TestBuildContainerAndPVCMetrics_PodIdentity(t *testing.T) {
	mainPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "web-1",
			Namespace:   "shop",
			UID:         types.UID("local-1"),
			Annotations: map[string]string{remotePodUIDAnnotation: "remote-1"},
		},
	}

	tests := []struct {
		name       string
		indexed    bool   // whether the exporter has a pod index holding mainPod
		kubeletNS  string // namespace kubelet reports
		kubeletUID string
		wantNS     string
	}{
		{name: "remote copy resolves to the main pod", indexed: true, kubeletNS: "shop-a1b2c3", kubeletUID: "remote-1", wantNS: "shop"},
		{name: "main pod UID resolves to itself", indexed: true, kubeletNS: "shop", kubeletUID: "local-1", wantNS: "shop"},
		{name: "unknown UID keeps kubelet identity", indexed: true, kubeletNS: "shop-a1b2c3", kubeletUID: "other", wantNS: "shop-a1b2c3"},
		{name: "no index keeps kubelet identity", indexed: false, kubeletNS: "shop-a1b2c3", kubeletUID: "remote-1", wantNS: "shop-a1b2c3"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u := &UnifiedExporter{nodeName: "edge-1"}
			if tt.indexed {
				u.podIndex = NewPodContainerIndex("edge-1", nil, false, testr.New(t))
				u.podIndex.updateContainerMap(mainPod)
			}

			var pod PodStats
			pod.PodRef.Name = "web-1"
			pod.PodRef.Namespace = tt.kubeletNS
			pod.PodRef.UID = tt.kubeletUID
			pod.Containers = []ContainerStats{{Name: "app"}}
			pod.VolumeStats = []VolumeStats{{PVCRef: &PVCRef{Name: "data"}}}

			cadvisor := map[string]*CAdvisorContainerMetrics{
				tt.kubeletNS + "/web-1/app": {DiskReadBytesPerSec: 7},
			}
			cgroup := map[string]CgroupSignals{
				tt.wantNS + "/web-1/app": {CfsPeriods: 11},
			}

			containers, pvcs := u.buildContainerAndPVCMetrics(
				&StatsSummary{Pods: []PodStats{pod}}, cadvisor, nil, cgroup, time.Now())

			require.Len(t, containers, 1)
			assert.Equal(t, tt.wantNS, containers[0].Namespace)
			assert.Equal(t, "web-1", containers[0].Pod)
			assert.InDelta(t, 7, containers[0].DiskReadBytesPerSec, 0, "cAdvisor joined on kubelet podRef")
			assert.Equal(t, int64(11), containers[0].CfsPeriods, "cgroup joined on resolved identity")

			require.Len(t, pvcs, 1)
			assert.Equal(t, tt.wantNS, pvcs[0].Namespace)
		})
	}
}
