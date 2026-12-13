package zxporternetmon_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/devzero-inc/zxporter/helm-chart/internal/charttest"
)

var edgeOn = charttest.Set(
	"global.edgeMachines.enabled=true",
	"global.edgeMachines.apiServer=https://main.example:443",
)

// edgeTerm reports whether a term targets edge machines: it requires
// devzero.io/edge-machine=true and does not exclude virtual-kubelet nodes.
func edgeTerm(raw any) bool {
	_, _, excludesVirtual := termKeys(raw)
	term, _ := raw.(map[string]any)
	exprs, _ := term["matchExpressions"].([]any)
	for _, e := range exprs {
		expr := e.(map[string]any)
		values, _ := expr["values"].([]any)
		if expr["key"] == "devzero.io/edge-machine" && expr["operator"] == "In" &&
			reflect.DeepEqual(values, []any{"true"}) {
			return !excludesVirtual
		}
	}
	return false
}

// With edge machines on, every term the chart would render is rendered twice:
// once for real nodes (virtual nodes excluded) and once for edge machines.
// An empty user term matches nothing and is kept once.
func TestEdgeMachineTerms(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		wantTerms int
		wantEdge  int
	}{
		{"disabled", nil, 1, 0},
		{"enabled", edgeOn, 2, 1},
		{
			"enabled, user terms",
			append(append([]string{}, edgeOn...), charttest.SetJSON("affinity",
				`{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[`+
					`{"matchExpressions":[{"key":"pool","operator":"In","values":["a"]}]},{}]}}}`)...),
			3, 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			terms := netmonTerms(t, tc.args...)
			edge := 0
			for _, term := range terms {
				if edgeTerm(term) {
					edge++
				}
			}
			if len(terms) != tc.wantTerms || edge != tc.wantEdge {
				t.Errorf("%d terms, %d for edge machines; want %d and %d: %v", len(terms), edge, tc.wantTerms, tc.wantEdge, terms)
			}
		})
	}
}

func TestEdgeMachineAPIAccess(t *testing.T) {
	if _, err := charttest.TryRender(t, platformSpec, charttest.Set("global.edgeMachines.enabled=true")...); err == nil ||
		!strings.Contains(err.Error(), "global.edgeMachines.apiServer is required") {
		t.Fatalf("render without apiServer: err = %v, want the required-value error", err)
	}

	var kubeconfig string
	var spec map[string]any
	for _, obj := range charttest.Objects(t, charttest.Render(t, platformSpec, edgeOn...)) {
		meta, _ := obj.Doc["metadata"].(map[string]any)
		switch name, _ := meta["name"].(string); {
		case obj.Doc["kind"] == "ConfigMap" && strings.HasSuffix(name, "-edge-kubeconfig"):
			kubeconfig = charttest.StringMap(obj.Doc, "data")["kubeconfig"]
		case obj.Doc["kind"] == "DaemonSet":
			spec = obj.Doc["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
		}
	}
	if !strings.Contains(kubeconfig, `server: "https://main.example:443"`) {
		t.Errorf("edge kubeconfig lacks the main API server:\n%s", kubeconfig)
	}
	container := spec["containers"].([]any)[0].(map[string]any)
	if args := container["args"].([]any); !containsAny(args, "-metrics-kubeconfig=/etc/zxporter-edge/kubeconfig") {
		t.Errorf("netmon args lack the edge kubeconfig: %v", args)
	}
	tolerated := false
	for _, raw := range spec["tolerations"].([]any) {
		if raw.(map[string]any)["key"] == "virtual-node.liqo.io/not-allowed" {
			tolerated = true
		}
	}
	if !tolerated {
		t.Error("netmon does not tolerate the Liqo virtual-node taint")
	}
}

func containsAny(list []any, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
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
