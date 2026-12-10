package zxporternodemon_test

import (
	"testing"

	"github.com/devzero-inc/zxporter/helm-chart/internal/charttest"
)

const computeType = "eks.amazonaws.com/compute-type"

func userAffinity(terms string) []string {
	return charttest.SetJSON("nodemon.affinity",
		`{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":`+terms+`}},`+
			`"podAntiAffinity":{}}`)
}

// EKS Fargate rejects DaemonSet and hostPID pods, and nodemon tolerates every
// taint, so only node affinity keeps its DaemonSets off Fargate. A
// virtual-kubelet node is the same case: Liqo labels its virtual nodes
// type=virtual-kubelet and taints them NoExecute, which nodemon tolerates, so
// without the exclusion the pod sits in OffloadingBackOff forever and every
// `helm upgrade --wait` times out. Every render variant must exclude both while
// still scheduling on the EC2 twin, including when the user brings an affinity
// of their own.
func TestNoDaemonSetSchedulesOnFargateOrVirtualNodes(t *testing.T) {
	poolA := userAffinity(`[{"matchExpressions":[{"key":"pool","operator":"In","values":["a"]}]}]`)
	dcgmOff := charttest.Set("dcgmExporter.enabled=false")
	gpuOperator := map[string]string{"nvidia.com/gpu.present": "true"}

	for _, tc := range []struct {
		name string
		args []string
		// labels are shared by the EC2 node and its Fargate twin.
		labels map[string]string
		want   string
	}{
		{"default values, cpu node", nil, map[string]string{}, "zxporter-nodemon"},
		{"default values, gpu operator node", nil, gpuOperator, "zxporter-nodemon-gpu"},
		{
			"default values, plain gpu node", nil,
			map[string]string{"k8s.amazonaws.com/accelerator": "nvidia-tesla-t4"},
			"zxporter-nodemon-gpu-default-runtime",
		},
		{"everyNode, gpu operator node", charttest.Set("dcgmExporter.mode=everyNode"), gpuOperator, "zxporter-nodemon-gpu"},
		{"dcgm disabled", dcgmOff, map[string]string{}, "zxporter-nodemon"},
		// dcgm disabled renders one DaemonSet from the user's affinity alone.
		{"dcgm disabled, user affinity", append(dcgmOff, poolA...), map[string]string{"pool": "a"}, "zxporter-nodemon"},
		{
			"user affinity, gpu node", poolA,
			map[string]string{"pool": "a", "nvidia.com/gpu.present": "true"},
			"zxporter-nodemon-gpu",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sets := daemonSets(t, tc.args...)
			ec2 := map[string]string{computeType: "ec2"}
			fargate := map[string]string{computeType: "fargate"}
			// The labels Liqo puts on a virtual node, verified on a peered EKS pair.
			liqo := map[string]string{"type": "virtual-kubelet", "liqo.io/type": "virtual-node"}
			for k, v := range tc.labels {
				ec2[k] = v
				fargate[k] = v
				liqo[k] = v
			}
			if got := place(t, sets, ec2).daemonSet; got != tc.want {
				t.Errorf("ec2 node %v: got %s, want %s", ec2, got, tc.want)
			}
			for _, ds := range sets {
				if ds.matches(t, fargate) {
					t.Errorf("%s schedules on Fargate node %v", ds.name, fargate)
				}
				if ds.matches(t, liqo) {
					t.Errorf("%s schedules on virtual-kubelet node %v", ds.name, liqo)
				}
			}
		})
	}
}

// An empty user term matches no node. Adding the Fargate exclusion (or a GPU
// variant's selector) to it would make it match every other node, widening
// the user's placement beyond the terms they did write.
func TestEmptyUserTermDoesNotWidenPlacement(t *testing.T) {
	affinity := userAffinity(`[{},{"matchExpressions":[{"key":"pool","operator":"In","values":["a"]}]}]`)
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"default values", affinity},
		{"dcgm disabled", append(charttest.Set("dcgmExporter.enabled=false"), affinity...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sets := daemonSets(t, tc.args...)
			if got := place(t, sets, map[string]string{"pool": "a"}).daemonSet; got != "zxporter-nodemon" {
				t.Errorf("pool a node: got %s, want zxporter-nodemon", got)
			}
			outside := map[string]string{"pool": "b", "nvidia.com/gpu.present": "true"}
			for _, node := range []map[string]string{{"pool": "b"}, outside} {
				for _, ds := range sets {
					if ds.matches(t, node) {
						t.Errorf("%s schedules on %v, outside the user's terms", ds.name, node)
					}
				}
			}
		})
	}
}
