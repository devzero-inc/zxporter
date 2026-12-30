package zxporter_test

import (
	"os"
	"slices"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/devzero-inc/zxporter/helm-chart/internal/charttest"
)

// zxporter is sold as a read-only collector, and its RBAC is what a customer's
// security review reads. These tests hold the chart to that: every grant the
// controller's ServiceAccount receives at cluster scope is a read, and every
// write it holds is namespaced and, wherever RBAC allows it, limited to a named
// object. The grants were once much wider (create/update on Deployments,
// Services, ServiceAccounts, RBAC objects and APIServices, Secret create, a
// cluster-wide ConfigMap update), all of it dead.

const (
	controllerSA = "devzero-zxporter-controller-manager"
	secrets      = "secrets"
)

var rbacSpec = charttest.Spec{
	ChartDir: ".",
	BaseArgs: []string{
		"--set", "global.k8sProvider=aws",
		"--set", "zxporter.clusterToken=test-token",
		"--set", "zxporter.kubeContextName=test-cluster",
	},
}

// rbacVariants covers every value that changes what the controller is granted.
var rbacVariants = map[string][]string{
	"default":        nil,
	"ConfigMap mode": {"--set", "zxporter.useSecretForToken=false"},
	"cluster sizer":  {"--set", "clusterSizer.enabled=true"},
	"GPU runtime off": {
		"--set", "global.gpuRuntime.mode=default",
	},
	"custom ConfigMaps": {
		"--set-json",
		`zxporter.customConfigMaps=[{"allNamespaces":true,"namePattern":"*"},{"namespaces":["a"],"names":["x"]}]`,
	},
}

var readVerbs = []string{"get", "list", "watch"}

// grant is one (apiGroup, resource, resourceName, verb) the rules allow. An
// empty resourceName means "any name".
type grant struct{ group, resource, name, verb string }

type rule struct {
	APIGroups       []string `json:"apiGroups"`
	Resources       []string `json:"resources"`
	ResourceNames   []string `json:"resourceNames"`
	Verbs           []string `json:"verbs"`
	NonResourceURLs []string `json:"nonResourceURLs"`
}

func rulesOf(t *testing.T, doc map[string]any) []rule {
	t.Helper()
	raw, err := yaml.Marshal(doc["rules"])
	if err != nil {
		t.Fatalf("marshalling rules of %s: %v", charttest.Describe(doc), err)
	}
	var rules []rule
	if err := yaml.Unmarshal(raw, &rules); err != nil {
		t.Fatalf("decoding rules of %s: %v", charttest.Describe(doc), err)
	}
	return rules
}

func expand(rules []rule) []grant {
	var out []grant
	for _, r := range rules {
		names := r.ResourceNames
		if len(names) == 0 {
			names = []string{""}
		}
		for _, g := range r.APIGroups {
			for _, res := range r.Resources {
				for _, n := range names {
					for _, v := range r.Verbs {
						out = append(out, grant{g, res, n, v})
					}
				}
			}
		}
	}
	return out
}

// boundRoles returns the rules of every Role and ClusterRole the chart binds to
// the controller's ServiceAccount, keyed by binding kind ("ClusterRoleBinding"
// or "RoleBinding") and then by role name.
func boundRoles(t *testing.T, objects []charttest.Object) map[string]map[string][]rule {
	t.Helper()
	roles := map[string]map[string]any{}
	for _, o := range objects {
		if o.FromSubchart() {
			continue
		}
		if k := o.Doc["kind"]; k == "Role" || k == "ClusterRole" {
			roles[k.(string)+"/"+name(o.Doc)] = o.Doc
		}
	}

	out := map[string]map[string][]rule{"ClusterRoleBinding": {}, "RoleBinding": {}}
	for _, o := range objects {
		kind, _ := o.Doc["kind"].(string)
		if o.FromSubchart() || (kind != "ClusterRoleBinding" && kind != "RoleBinding") {
			continue
		}
		subjects, _ := o.Doc["subjects"].([]any)
		bindsController := slices.ContainsFunc(subjects, func(s any) bool {
			m, _ := s.(map[string]any)
			return m["kind"] == "ServiceAccount" && m["name"] == controllerSA
		})
		if !bindsController {
			continue
		}
		ref, _ := o.Doc["roleRef"].(map[string]any)
		key := ref["kind"].(string) + "/" + ref["name"].(string)
		role, ok := roles[key]
		if !ok {
			t.Errorf("%s binds %s, which the chart does not render", charttest.Describe(o.Doc), key)
			continue
		}
		out[kind][key] = rulesOf(t, role)
	}
	return out
}

func name(doc map[string]any) string {
	meta, _ := doc["metadata"].(map[string]any)
	n, _ := meta["name"].(string)
	return n
}

// At cluster scope the controller may only read. The one exception is the
// delegated authn/authz checks that guard its own /metrics endpoint: creating a
// TokenReview or SubjectAccessReview asks the API server a question and
// persists nothing.
func TestControllerHoldsNoClusterScopedWrite(t *testing.T) {
	reviews := map[grant]bool{
		{"authentication.k8s.io", "tokenreviews", "", "create"}:        true,
		{"authorization.k8s.io", "subjectaccessreviews", "", "create"}: true,
	}
	for variant, args := range rbacVariants {
		t.Run(variant, func(t *testing.T) {
			bound := boundRoles(t, charttest.Objects(t, charttest.Render(t, rbacSpec, args...)))
			if len(bound["ClusterRoleBinding"]) == 0 {
				t.Fatal("no ClusterRole is bound to the controller")
			}
			for role, rules := range bound["ClusterRoleBinding"] {
				for _, g := range expand(rules) {
					if !slices.Contains(readVerbs, g.verb) && !reviews[g] {
						t.Errorf("%s grants %+v at cluster scope", role, g)
					}
					if g.resource == secrets || (g.resource == "*" && g.group == "") {
						t.Errorf("%s grants Secret access at cluster scope: %+v", role, g)
					}
				}
			}
		})
	}
}

// Namespaced writes must name their object. RBAC cannot restrict create by
// name, so the leader-election Lease create and Event create/patch are the only
// unnamed writes allowed, and Secret create is not allowed at all: anything that
// can create a Secret in zxporter's namespace can mint a ServiceAccount token
// for a neighbour there.
func TestControllerWritesAreNamedAndNamespaced(t *testing.T) {
	unnamed := map[grant]bool{
		{"coordination.k8s.io", "leases", "", "create"}: true,
		{"", "events", "", "create"}:                    true,
		{"", "events", "", "patch"}:                     true,
	}
	for variant, args := range rbacVariants {
		t.Run(variant, func(t *testing.T) {
			bound := boundRoles(t, charttest.Objects(t, charttest.Render(t, rbacSpec, args...)))
			for role, rules := range bound["RoleBinding"] {
				for _, g := range expand(rules) {
					if g.resource == secrets && g.name == "" {
						t.Errorf("%s grants %s on every Secret in the namespace", role, g.verb)
					}
					if !slices.Contains(readVerbs, g.verb) && g.name == "" && !unnamed[g] {
						t.Errorf("%s grants an unnamed write: %+v", role, g)
					}
				}
			}
		})
	}
}

// Token storage gets exactly the store the controller writes to: the runtime
// Secret in Secret mode, the env ConfigMap in ConfigMap mode, never both, and
// never the user's credentials Secret, which the kubelet reads for it.
func TestTokenStoreGrantFollowsTheStorageMode(t *testing.T) {
	cases := []struct {
		mode string
		args []string
		want grant
		not  []grant
	}{
		{
			mode: "Secret mode",
			want: grant{"", secrets, "devzero-zxporter-token", "update"},
			not:  []grant{{"", "configmaps", "devzero-zxporter-env-config", "update"}},
		},
		{
			mode: "ConfigMap mode",
			args: []string{"--set", "zxporter.useSecretForToken=false"},
			want: grant{"", "configmaps", "devzero-zxporter-env-config", "update"},
			not:  []grant{{"", secrets, "devzero-zxporter-token", "update"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			bound := boundRoles(t, charttest.Objects(t, charttest.Render(t, rbacSpec, tc.args...)))
			var all []grant
			for _, rules := range bound["RoleBinding"] {
				all = append(all, expand(rules)...)
			}
			if !slices.Contains(all, tc.want) {
				t.Errorf("missing %+v", tc.want)
			}
			for _, g := range tc.not {
				if slices.Contains(all, g) {
					t.Errorf("unexpected %+v", g)
				}
			}
			for _, g := range all {
				if g.resource == secrets && g.name == "devzero-zxporter-credentials" {
					t.Errorf("grants %s on the credentials Secret, which only the kubelet reads", g.verb)
				}
			}
		})
	}
}

// The kustomize/dist ClusterRole is generated from the kubebuilder markers;
// the chart's is hand-written. They must grant the same thing.
func TestManagerRoleMatchesTheKubebuilderRole(t *testing.T) {
	raw, err := os.ReadFile("../../config/rbac/role.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var generated map[string]any
	if err := yaml.Unmarshal(raw, &generated); err != nil {
		t.Fatal(err)
	}

	var chart map[string]any
	for _, o := range charttest.Objects(t, charttest.Render(t, rbacSpec)) {
		if o.Doc["kind"] == "ClusterRole" && name(o.Doc) == "devzero-zxporter-manager-role" {
			chart = o.Doc
		}
	}
	if chart == nil {
		t.Fatal("chart renders no devzero-zxporter-manager-role")
	}

	want, got := grantSet(expand(rulesOf(t, generated))), grantSet(expand(rulesOf(t, chart)))
	for _, g := range diff(want, got) {
		t.Errorf("config/rbac/role.yaml grants %s; the chart does not", g)
	}
	for _, g := range diff(got, want) {
		t.Errorf("the chart grants %s; config/rbac/role.yaml does not", g)
	}
}

func grantSet(gs []grant) map[grant]bool {
	m := make(map[grant]bool, len(gs))
	for _, g := range gs {
		m[g] = true
	}
	return m
}

func diff(a, b map[grant]bool) []string {
	var out []string
	for g := range a {
		if !b[g] {
			out = append(out, strings.Join([]string{g.group, g.resource, g.name, g.verb}, "/"))
		}
	}
	sort.Strings(out)
	return out
}
