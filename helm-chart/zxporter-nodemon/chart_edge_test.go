package zxporternodemon_test

import (
	"strings"
	"testing"

	"github.com/devzero-inc/zxporter/helm-chart/internal/charttest"
)

// Edge machines are real machines in another cluster, each exposed here as a
// Liqo virtual node labelled devzero.io/edge-machine=true. With
// global.edgeMachines.enabled, nodemon runs on them; every other virtual node
// stays excluded.
var edgeOn = charttest.Set(
	"global.edgeMachines.enabled=true",
	"global.edgeMachines.apiServer=https://main.example:443",
)

// The labels on an edge machine's virtual node: Liqo's, plus ours.
func edgeMachine(extra map[string]string) map[string]string {
	labels := map[string]string{
		"type":                    "virtual-kubelet",
		"liqo.io/type":            "virtual-node",
		"devzero.io/edge-machine": "true",
	}
	for k, v := range extra {
		labels[k] = v
	}
	return labels
}

func TestEdgeMachinePlacement(t *testing.T) {
	plainLiqo := map[string]string{"type": "virtual-kubelet", "liqo.io/type": "virtual-node"}
	gpu := edgeMachine(map[string]string{"nvidia.com/gpu.present": "true"})
	poolA := append(append([]string{}, edgeOn...),
		userAffinity(`[{"matchExpressions":[{"key":"pool","operator":"In","values":["a"]}]}]`)...)
	for _, tc := range []struct {
		name   string
		args   []string
		labels map[string]string
		want   string // "" = no DaemonSet schedules there
	}{
		{"disabled, edge machine", nil, edgeMachine(nil), ""},
		{"enabled, cpu edge machine", edgeOn, edgeMachine(nil), "zxporter-nodemon"},
		{"enabled, gpu edge machine", edgeOn, gpu, "zxporter-nodemon-gpu"},
		{"enabled, plain Liqo virtual node", edgeOn, plainLiqo, ""},
		{"enabled, user affinity still applies to edge machines", poolA, edgeMachine(nil), ""},
		{"enabled, user affinity matching it", poolA, edgeMachine(map[string]string{"pool": "a"}), "zxporter-nodemon"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, ds := range daemonSets(t, tc.args...) {
				if ds.matches(t, tc.labels) {
					got = append(got, ds.name)
				}
			}
			switch {
			case tc.want == "" && len(got) > 0:
				t.Errorf("%v schedule on %v, want none", got, tc.labels)
			case tc.want != "" && (len(got) != 1 || got[0] != tc.want):
				t.Errorf("%v schedule on %v, want only %s", got, tc.labels, tc.want)
			}
		})
	}
}

// On an edge machine the in-cluster API address is the edge cluster's, so
// nodemon must read a kubeconfig for the main cluster, tolerate the virtual
// node's taint, and fail to render without the address.
func TestEdgeMachineAPIAccess(t *testing.T) {
	if _, err := charttest.TryRender(t, platformSpec, charttest.Set("global.edgeMachines.enabled=true")...); err == nil ||
		!strings.Contains(err.Error(), "global.edgeMachines.apiServer is required") {
		t.Fatalf("render without apiServer: err = %v, want the required-value error", err)
	}

	objects := charttest.Objects(t, charttest.Render(t, platformSpec, edgeOn...))
	var kubeconfig string
	for _, obj := range objects {
		if obj.Doc["kind"] == "ConfigMap" && strings.HasSuffix(objName(obj), "-edge-kubeconfig") {
			kubeconfig = charttest.StringMap(obj.Doc, "data")["kubeconfig"]
		}
	}
	for _, want := range []string{
		`server: "https://main.example:443"`,
		"certificate-authority: /var/run/secrets/kubernetes.io/serviceaccount/ca.crt",
		"tokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token",
	} {
		if !strings.Contains(kubeconfig, want) {
			t.Errorf("edge kubeconfig lacks %q:\n%s", want, kubeconfig)
		}
	}

	for name, tmpl := range charttest.PodTemplates(objects, true) {
		spec, _ := tmpl["spec"].(map[string]any)
		if !tolerates(spec, "virtual-node.liqo.io/not-allowed") {
			t.Errorf("%s does not tolerate the Liqo virtual-node taint", name)
		}
		containers, _ := spec["containers"].([]any)
		nodemon, _ := containers[0].(map[string]any)
		if env := envValue(nodemon, "KUBE_CONFIG_PATH"); env != "/etc/zxporter/edge/kubeconfig" {
			t.Errorf("%s KUBE_CONFIG_PATH = %q", name, env)
		}
		if !mounts(nodemon, "/etc/zxporter/edge") {
			t.Errorf("%s does not mount the edge kubeconfig", name)
		}
	}

	// Off by default: nothing edge-specific renders.
	for _, obj := range charttest.Objects(t, charttest.Render(t, platformSpec)) {
		if strings.HasSuffix(objName(obj), "-edge-kubeconfig") {
			t.Errorf("edge kubeconfig rendered with edge machines disabled")
		}
	}
}

func tolerates(spec map[string]any, key string) bool {
	tolerations, _ := spec["tolerations"].([]any)
	for _, raw := range tolerations {
		if tol, _ := raw.(map[string]any); tol["key"] == key {
			return true
		}
	}
	return false
}

func envValue(container map[string]any, name string) string {
	env, _ := container["env"].([]any)
	for _, raw := range env {
		if e, _ := raw.(map[string]any); e["name"] == name {
			v, _ := e["value"].(string)
			return v
		}
	}
	return ""
}

func mounts(container map[string]any, path string) bool {
	vms, _ := container["volumeMounts"].([]any)
	for _, raw := range vms {
		if vm, _ := raw.(map[string]any); vm["mountPath"] == path {
			return true
		}
	}
	return false
}

func objName(obj charttest.Object) string {
	meta, _ := obj.Doc["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	return name
}

// Changing only the API address must roll the pods: running clients keep the
// old address otherwise.
func TestEdgeKubeconfigChangeRollsThePods(t *testing.T) {
	checksums := func(apiServer string) map[string]string {
		t.Helper()
		objects := charttest.Objects(t, charttest.Render(t, platformSpec, charttest.Set(
			"global.edgeMachines.enabled=true", "global.edgeMachines.apiServer="+apiServer)...))
		out := map[string]string{}
		for name, tmpl := range charttest.PodTemplates(objects, true) {
			out[name] = charttest.StringMap(tmpl, "metadata", "annotations")["checksum/edge-kubeconfig"]
		}
		return out
	}
	a, b := checksums("https://a.example"), checksums("https://b.example")
	if len(a) == 0 {
		t.Fatal("rendered no pod templates")
	}
	for name, sum := range a {
		if sum == "" || sum == b[name] {
			t.Errorf("%s: checksum %q does not change with the API address (%q)", name, sum, b[name])
		}
	}
}
