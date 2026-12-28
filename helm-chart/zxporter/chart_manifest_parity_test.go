package zxporter_test

import (
	"fmt"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/devzero-inc/zxporter/helm-chart/internal/charttest"
)

// zxporter ships two ways: this chart, and the dist/install*.yaml bundles that
// `make build-installer` assembles from kustomize (config/) plus a
// `helm template` of the nodemon chart, which dakr serves to the curl
// installer. The controller's Deployment, ConfigMap, Secret and RBAC come from
// two hand-kept sources, so nothing but this test keeps them alike.
//
// The kind compat matrix (zxporter-k8s-compat.yml) installs both ways, but it
// only proves that each install collects data, not that they install the same
// thing. This test compares every object the two render, so drift fails in
// seconds instead of on a cluster, or not at all.
//
// It also reads the committed bundles, so a chart change that is not followed
// by `make build-installer` fails here as well as in the installer check.

// parityBundles maps each committed bundle to the chart values that should
// render the same objects. The extra flags mirror the nodemon `helm template`
// calls in the Makefile's build-installer target.
var parityBundles = map[string][]string{
	"install.yaml":             charttest.Set("global.k8sProvider=other"),
	"install-lowpriv.yaml":     charttest.Set("global.k8sProvider=other", "zxporter-nodemon.runtimeMetrics.enabled=false"),
	"install-gcp.yaml":         charttest.Set("global.k8sProvider=gcp"),
	"install-gcp-lowpriv.yaml": charttest.Set("global.k8sProvider=gcp", "zxporter-nodemon.runtimeMetrics.enabled=false"),
}

var paritySpec = charttest.Spec{
	ChartDir: ".",
	BaseArgs: []string{
		"--namespace", "devzero-system",
		"--set", "zxporter.clusterToken=test-token",
		"--set", "zxporter.kubeContextName=test-cluster",
	},
}

const kindClusterRole = "ClusterRole"

// Objects only one install has, each for a reason.
var (
	// The chart's pre-install hook adopts a CollectionPolicy CRD that an
	// earlier non-Helm install left behind; kubectl apply needs no adoption.
	// Its objects carry the release name, so they are matched by suffix.
	chartOnlySuffix  = "/release-zxporter-crd-adopt"
	chartOnlyObjects = map[string]string{
		// The input-credentials Secret holds the token or PAT given as chart
		// values. The installer templates the token straight into the token
		// Secret instead.
		"Secret/devzero-system/devzero-zxporter-credentials": "chart token values",
	}
	// helm install --create-namespace makes the namespace; kubectl apply needs
	// it in the bundle.
	manifestOnlyObjects = map[string]string{
		"Namespace//devzero-system": "created by helm --create-namespace",
	}
)

// Grants only the bundle holds, by object. Each is a deliberate difference.
var manifestOnlyGrants = map[string]map[string]string{
	"Role/devzero-system/devzero-zxporter-leader-election-role": {
		// The chart grants ConfigMap token storage only when
		// zxporter.useSecretForToken=false (TestTokenStoreGrantFollowsTheStorageMode).
		// The bundle cannot know: the mode is a ConfigMap value a user can flip
		// after install, so it keeps the named ConfigMap writable.
		"/configmaps/devzero-zxporter-env-config/get":    "token storage mode is flippable after install",
		"/configmaps/devzero-zxporter-env-config/update": "token storage mode is flippable after install",
	},
}

// Keys only one side's env ConfigMap carries. The values are not compared:
// the bundle holds the curl installer's {{ .placeholders }}.
var (
	chartOnlyConfigKeys = map[string]string{
		"CLUSTER_ID":          "chart value zxporter.clusterId",
		"DISABLE_GPU_METRICS": "chart value; unset reads as false",
		"LOG_LEVEL":           "chart value zxporter.logLevel; unset reads as the default level",
	}
	manifestOnlyConfigKeys = map[string]string{
		// The installer templates the token into the ConfigMap and the Secret;
		// the chart keeps it in the Secret only.
		"CLUSTER_TOKEN": "installer placeholder",
	}
)

func TestChartAndInstallerBundlesInstallTheSameObjects(t *testing.T) {
	for file, args := range parityBundles {
		t.Run(file, func(t *testing.T) {
			raw, err := os.ReadFile("../../dist/" + file)
			if err != nil {
				t.Fatal(err)
			}
			chart := byID(charttest.Objects(t, charttest.Render(t, paritySpec, args...)))
			bundle := byID(charttest.Objects(t, string(raw)))

			for _, id := range sortedKeys(chart) {
				if _, ok := bundle[id]; !ok && !strings.HasSuffix(id, chartOnlySuffix) && chartOnlyObjects[id] == "" {
					t.Errorf("the chart renders %s; dist/%s does not", id, file)
				}
			}
			for _, id := range sortedKeys(bundle) {
				c, ok := chart[id]
				if !ok {
					if manifestOnlyObjects[id] == "" {
						t.Errorf("dist/%s has %s; the chart does not render it", file, id)
					}
					continue
				}
				for _, d := range objectDiff(t, id, c, bundle[id]) {
					t.Errorf("%s: %s", id, d)
				}
			}
		})
	}
}

// The object comparison leaves labels out, because each install labels its
// objects its own way. What has to hold in both is that every Service still
// selects pods: a selector that matches no pod template silently cuts the
// controller's MPA endpoint or metrics off.
func TestChartAndInstallerBundlesWireServicesToTheirPods(t *testing.T) {
	for file, args := range parityBundles {
		t.Run(file, func(t *testing.T) {
			raw, err := os.ReadFile("../../dist/" + file)
			if err != nil {
				t.Fatal(err)
			}
			for install, objects := range map[string][]charttest.Object{
				"the chart":    charttest.Objects(t, charttest.Render(t, paritySpec, args...)),
				"dist/" + file: charttest.Objects(t, string(raw)),
			} {
				var podLabels []map[string]string
				for _, o := range objects {
					if k := o.Doc["kind"]; k == "Deployment" || k == "DaemonSet" {
						podLabels = append(podLabels, charttest.StringMap(o.Doc, "spec", "template", "metadata", "labels"))
					}
				}
				for _, o := range objects {
					if o.Doc["kind"] != "Service" {
						continue
					}
					selector := charttest.StringMap(o.Doc, "spec", "selector")
					if len(selector) == 0 {
						continue
					}
					if !slices.ContainsFunc(podLabels, func(labels map[string]string) bool { return selects(selector, labels) }) {
						t.Errorf("in %s, %s selects %v, which no pod template carries", install, charttest.Describe(o.Doc), selector)
					}
				}
			}
		})
	}
}

func selects(selector, labels map[string]string) bool {
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return true
}

func byID(objects []charttest.Object) map[string]map[string]any {
	out := make(map[string]map[string]any, len(objects))
	for _, o := range objects {
		meta, _ := o.Doc["metadata"].(map[string]any)
		ns, _ := meta["namespace"].(string)
		out[fmt.Sprintf("%s/%s/%s", o.Doc["kind"], ns, name(o.Doc))] = o.Doc
	}
	return out
}

// objectDiff returns how the chart's object and the bundle's differ in what
// they install. Metadata is left out: the chart adds Helm's labels and the
// site-metadata contract, the bundle kustomize's.
func objectDiff(t *testing.T, id string, chart, bundle map[string]any) []string {
	switch chart["kind"] {
	case "Role", kindClusterRole:
		want := grantSet(expand(rulesOf(t, bundle)))
		got := grantSet(expand(rulesOf(t, chart)))
		var out []string
		for _, g := range diff(want, got) {
			if manifestOnlyGrants[id][g] != "" {
				continue
			}
			out = append(out, "the bundle grants "+g+"; the chart does not")
		}
		for _, g := range diff(got, want) {
			out = append(out, "the chart grants "+g+"; the bundle does not")
		}
		wantURLs, gotURLs := urlGrants(t, bundle), urlGrants(t, chart)
		for _, g := range diff(wantURLs, gotURLs) {
			out = append(out, "the bundle grants non-resource "+g+"; the chart does not")
		}
		for _, g := range diff(gotURLs, wantURLs) {
			out = append(out, "the chart grants non-resource "+g+"; the bundle does not")
		}
		return out
	case "ConfigMap":
		return keyDiff(chart, bundle, "data", chartOnlyConfigKeys, manifestOnlyConfigKeys)
	case "Secret":
		// The chart writes base64 data, the bundle an installer placeholder in
		// stringData.
		return keyDiff(chart, bundle, "", nil, nil)
	case "Service":
		// Each install selects its own pods' labels.
		chart, bundle = without(chart, "spec", "selector"), without(bundle, "spec", "selector")
	}
	var out []string
	walkDiff(normalize(body(chart)), normalize(body(bundle)), "", &out)
	return out
}

// urlGrants returns a role's nonResourceURLs grants (such as get on /metrics),
// which expand leaves out.
func urlGrants(t *testing.T, doc map[string]any) map[grant]bool {
	out := map[grant]bool{}
	for _, r := range rulesOf(t, doc) {
		for _, u := range r.NonResourceURLs {
			for _, v := range r.Verbs {
				out[grant{resource: u, verb: v}] = true
			}
		}
	}
	return out
}

func body(doc map[string]any) map[string]any {
	out := make(map[string]any, len(doc))
	for k, v := range doc {
		if k != "metadata" {
			out[k] = v
		}
	}
	return out
}

// keyDiff compares the key sets of data (or, with field "", of data and
// stringData together), allowing the listed one-sided keys.
func keyDiff(chart, bundle map[string]any, field string, chartOnly, bundleOnly map[string]string) []string {
	keys := func(doc map[string]any) map[string]bool {
		out := map[string]bool{}
		fields := []string{field}
		if field == "" {
			fields = []string{"data", "stringData"}
		}
		for _, f := range fields {
			m, _ := doc[f].(map[string]any)
			for k := range m {
				out[k] = true
			}
		}
		return out
	}
	c, b := keys(chart), keys(bundle)
	var out []string
	for _, k := range sortedKeys(c) {
		if !b[k] && chartOnly[k] == "" {
			out = append(out, "key "+k+" is set by the chart only")
		}
	}
	for _, k := range sortedKeys(b) {
		if !c[k] && bundleOnly[k] == "" {
			out = append(out, "key "+k+" is set by the bundle only")
		}
	}
	return out
}

func without(doc map[string]any, path ...string) map[string]any {
	raw, _ := yaml.Marshal(doc)
	var cp map[string]any
	_ = yaml.Unmarshal(raw, &cp)
	m := cp
	for _, p := range path[:len(path)-1] {
		next, ok := m[p].(map[string]any)
		if !ok {
			return cp
		}
		m = next
	}
	delete(m, path[len(path)-1])
	return cp
}

// normalize drops what legitimately differs between the two installs at any
// depth (labels and annotations, which TestChartAndInstallerBundlesWireServicesToTheirPods
// covers instead; the image registry, tag and pull policy, since the committed
// bundles carry build-time placeholders; empty maps),
// and the controller settings the chart exposes as values:
//   - --zap-log-level, from zxporter.logLevel;
//   - the http-metrics container port, which only the chart declares.
func normalize(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, val := range x {
			switch k {
			case "labels", "annotations", "imagePullPolicy":
				continue
			case "image":
				if ref, ok := val.(string); ok {
					out[k] = imageName(ref)
					continue
				}
			}
			n := normalize(val)
			if m, ok := n.(map[string]any); ok && len(m) == 0 {
				continue
			}
			out[k] = n
		}
		if ports, ok := out["ports"].([]any); ok {
			out["ports"] = dropNamed(ports, "http-metrics")
		}
		if args, ok := out["args"].([]any); ok {
			out["args"] = dropPrefixed(args, "--zap-log-level=")
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = normalize(e)
		}
		return out
	}
	return v
}

// imageName keeps only an image reference's name: "public.ecr.aws/devzeroinc/zxporter:v0.3.16"
// and "ttl.sh/zxporter:latest" both become "zxporter". A container pointed at
// the wrong image still differs.
func imageName(ref string) string {
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		ref = ref[i+1:]
	}
	if i := strings.Index(ref, ":"); i >= 0 {
		ref = ref[:i]
	}
	return ref
}

func dropNamed(items []any, n string) []any {
	out := make([]any, 0, len(items))
	for _, it := range items {
		if m, ok := it.(map[string]any); ok && m["name"] == n {
			continue
		}
		out = append(out, it)
	}
	return out
}

func dropPrefixed(items []any, prefix string) []any {
	out := make([]any, 0, len(items))
	for _, it := range items {
		if s, ok := it.(string); ok && strings.HasPrefix(s, prefix) {
			continue
		}
		out = append(out, it)
	}
	return out
}

// walkDiff records each path where a and b differ. Lists whose items all carry
// a name (containers, env, volumes, ports) are matched by name, so the report
// names the field rather than an index.
func walkDiff(a, b any, path string, out *[]string) {
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if aok && bok {
		keys := map[string]bool{}
		for k := range am {
			keys[k] = true
		}
		for k := range bm {
			keys[k] = true
		}
		for _, k := range sortedKeys(keys) {
			av, ain := am[k]
			bv, bin := bm[k]
			switch {
			case !bin:
				*out = append(*out, fmt.Sprintf("%s.%s is set by the chart only: %s", path, k, short(av)))
			case !ain:
				*out = append(*out, fmt.Sprintf("%s.%s is set by the bundle only: %s", path, k, short(bv)))
			default:
				walkDiff(av, bv, path+"."+k, out)
			}
		}
		return
	}
	if al, bl := named(a), named(b); al != nil && bl != nil {
		walkDiff(al, bl, path, out)
		return
	}
	if !reflect.DeepEqual(a, b) {
		*out = append(*out, fmt.Sprintf("%s differs: chart %s, bundle %s", path, short(a), short(b)))
	}
}

func named(v any) map[string]any {
	list, ok := v.([]any)
	if !ok || len(list) == 0 {
		return nil
	}
	out := map[string]any{}
	for _, it := range list {
		m, ok := it.(map[string]any)
		if !ok {
			return nil
		}
		n, ok := m["name"].(string)
		if !ok {
			return nil
		}
		out[n] = m
	}
	return out
}

func short(v any) string {
	raw, _ := yaml.Marshal(v)
	s := strings.TrimSpace(string(raw))
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
