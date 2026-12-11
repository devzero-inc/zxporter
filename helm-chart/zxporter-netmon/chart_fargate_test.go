package zxporternetmon_test

import (
	"reflect"
	"testing"

	"github.com/devzero-inc/zxporter/helm-chart/internal/charttest"
)

// EKS Fargate rejects DaemonSet and hostNetwork pods, and a virtual-kubelet
// node (Liqo, Azure ACI, Admiralty) has no host network to watch, so every
// required node selector term, the user's included, must exclude both and keep
// the user's own expressions.
func TestDaemonSetExcludesFargateAndVirtualNodesInEveryTerm(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		// wantKeys lists, per term, the expression keys besides the exclusions.
		wantKeys [][]string
	}{
		{"default values", nil, [][]string{nil}},
		{
			"user affinity",
			charttest.SetJSON("affinity",
				`{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[`+
					`{"matchExpressions":[{"key":"pool","operator":"In","values":["a"]}]},`+
					`{"matchFields":[{"key":"metadata.name","operator":"In","values":["n1"]}]}]}}}`),
			[][]string{{"pool"}, nil},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			terms := netmonTerms(t, tc.args...)
			if len(terms) != len(tc.wantKeys) {
				t.Fatalf("%d node selector terms, want %d: %v", len(terms), len(tc.wantKeys), terms)
			}
			for i, raw := range terms {
				keys, excludesFargate, excludesVirtual := termKeys(raw)
				if !excludesFargate {
					t.Errorf("term %d does not exclude Fargate: %v", i, raw)
				}
				if !excludesVirtual {
					t.Errorf("term %d does not exclude virtual-kubelet nodes: %v", i, raw)
				}
				if !reflect.DeepEqual(keys, tc.wantKeys[i]) {
					t.Errorf("term %d keys = %v, want %v", i, keys, tc.wantKeys[i])
				}
			}
		})
	}
}

// An empty user term matches no node; adding the Fargate expression to it
// would make netmon schedule on every non-Fargate node, outside the user's
// other terms. It must render unchanged.
func TestEmptyUserTermStaysEmpty(t *testing.T) {
	terms := netmonTerms(t, charttest.SetJSON("affinity",
		`{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[`+
			`{},{"matchExpressions":[{"key":"pool","operator":"In","values":["a"]}]}]}}}`)...)
	if len(terms) != 2 {
		t.Fatalf("%d node selector terms, want 2: %v", len(terms), terms)
	}
	if term, _ := terms[0].(map[string]any); len(term) != 0 {
		t.Errorf("empty user term rendered as %v, want {}", term)
	}
	if keys, excludesFargate, excludesVirtual := termKeys(terms[1]); !excludesFargate || !excludesVirtual ||
		!reflect.DeepEqual(keys, []string{"pool"}) {
		t.Errorf("pool term = %v, want pool AND not Fargate AND not virtual-kubelet", terms[1])
	}
}

// termKeys returns a term's expression keys other than the Fargate and
// virtual-kubelet exclusions, and whether the term carries each of them.
func termKeys(raw any) (keys []string, excludesFargate, excludesVirtual bool) {
	term, _ := raw.(map[string]any)
	exprs, _ := term["matchExpressions"].([]any)
	for _, e := range exprs {
		expr := e.(map[string]any)
		values, _ := expr["values"].([]any)
		if expr["key"] == "eks.amazonaws.com/compute-type" && expr["operator"] == "NotIn" &&
			reflect.DeepEqual(values, []any{"fargate"}) {
			excludesFargate = true
			continue
		}
		if expr["key"] == "type" && expr["operator"] == "NotIn" &&
			reflect.DeepEqual(values, []any{"virtual-kubelet"}) {
			excludesVirtual = true
			continue
		}
		keys = append(keys, expr["key"].(string))
	}
	return keys, excludesFargate, excludesVirtual
}

// netmonTerms renders the chart and returns its DaemonSet's required node
// selector terms.
func netmonTerms(t *testing.T, args ...string) []any {
	t.Helper()
	for _, obj := range charttest.Objects(t, charttest.Render(t, platformSpec, args...)) {
		if obj.Doc["kind"] != "DaemonSet" {
			continue
		}
		spec := obj.Doc["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
		affinity, _ := spec["affinity"].(map[string]any)
		nodeAffinity, _ := affinity["nodeAffinity"].(map[string]any)
		required, _ := nodeAffinity["requiredDuringSchedulingIgnoredDuringExecution"].(map[string]any)
		terms, _ := required["nodeSelectorTerms"].([]any)
		return terms
	}
	t.Fatal("no DaemonSet rendered")
	return nil
}
