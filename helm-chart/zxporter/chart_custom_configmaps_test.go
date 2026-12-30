package zxporter_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/devzero-inc/zxporter/helm-chart/internal/charttest"
	"github.com/devzero-inc/zxporter/internal/collector"
)

// zxporter.customConfigMaps is the only value that widens what zxporter may
// read. These tests pin what each form of a rule grants, and that no rule
// grants nothing.

const (
	customConfigMaps = "zxporter.customConfigMaps"
	kindConfigMap    = "ConfigMap"
	kindRole         = "Role"
)

var customConfigMapsSpec = charttest.Spec{
	ChartDir: ".",
	BaseArgs: append([]string{"--namespace", "devzero-system"}, rbacSpec.BaseArgs...),
}

// customConfigMapGrants returns the ConfigMap grants bound to the controller
// beyond those of a default install, as "namespace/resourceName" ("*" for any)
// to verbs, and the CUSTOM_CONFIGMAPS setting.
func customConfigMapGrants(t *testing.T, manifests string) (map[string][]string, string) {
	t.Helper()
	const objectName = "devzero-zxporter-custom-configmaps"
	grants := map[string][]string{}
	bound := map[string]bool{}
	setting := ""
	for _, o := range charttest.Objects(t, manifests) {
		meta, _ := o.Doc["metadata"].(map[string]any)
		namespace, _ := meta["namespace"].(string)
		if o.Doc["kind"] == kindConfigMap && name(o.Doc) == "devzero-zxporter-env-config" {
			data, _ := o.Doc["data"].(map[string]any)
			setting, _ = data["CUSTOM_CONFIGMAPS"].(string)
		}
		if name(o.Doc) != objectName {
			continue
		}
		scope := namespace
		if scope == "" {
			scope = "*"
		}
		switch kind := o.Doc["kind"]; kind {
		case kindRole, kindClusterRole:
			if (kind == kindClusterRole) != (namespace == "") {
				t.Errorf("%v in namespace %q", kind, namespace)
			}
			for _, g := range expand(rulesOf(t, o.Doc)) {
				if g.group != "" || g.resource != "configmaps" || !slices.Contains(readVerbs, g.verb) {
					t.Errorf("grants more than reading ConfigMaps: %+v", g)
				}
				configMap := g.name
				if configMap == "" {
					configMap = "*"
				}
				grants[scope+"/"+configMap] = append(grants[scope+"/"+configMap], g.verb)
			}
		case "RoleBinding", "ClusterRoleBinding":
			ref, _ := o.Doc["roleRef"].(map[string]any)
			subjects, _ := o.Doc["subjects"].([]any)
			wantRef := map[string]any{
				"apiGroup": "rbac.authorization.k8s.io",
				"kind":     strings.TrimSuffix(kind.(string), "Binding"),
				"name":     objectName,
			}
			wantSubjects := []any{map[string]any{
				"kind": "ServiceAccount", "name": controllerSA, "namespace": "devzero-system",
			}}
			if !reflect.DeepEqual(ref, wantRef) || !reflect.DeepEqual(subjects, wantSubjects) {
				t.Errorf("%s binds %v to %v", charttest.Describe(o.Doc), ref, subjects)
			}
			bound[scope] = true
		}
	}
	for grant := range grants {
		if scope, _, _ := strings.Cut(grant, "/"); !bound[scope] {
			t.Errorf("the role for %s is not bound", scope)
		}
	}
	return grants, setting
}

func TestCustomConfigMapsGrantOnlyWhatTheRulesNeed(t *testing.T) {
	for name, tc := range map[string]struct {
		rules string
		want  []string
	}{
		"no rules":                         {`[]`, nil},
		"null, as --reuse-values sets":     {`null`, nil},
		"names in a namespace":             {`[{"namespaces":["a"],"names":["x","y"]}]`, []string{"a/x", "a/y"}},
		"names in every namespace":         {`[{"allNamespaces":true,"names":["x"]}]`, []string{"*/x"}},
		"a pattern in two namespaces":      {`[{"namespaces":["a","b"],"namePattern":"x-*"}]`, []string{"a/*", "b/*"}},
		"names in a namespace pattern":     {`[{"namespacePattern":"a-*","names":["x"]}]`, []string{"*/x"}},
		"a pattern in a namespace pattern": {`[{"namespacePattern":"a-?","namePattern":"x-*"}]`, []string{"*/*"}},
		"a prefixed label, no value": {
			`[{"namespaces":["a"],"matchLabels":{"example.com/App_1":""}}]`,
			[]string{"a/*"},
		},
		"labels in every namespace": {`[{"allNamespaces":true,"matchLabels":{"app":"x"}}]`, []string{"*/*"}},
		"two rules on one namespace": {
			`[{"namespaces":["a"],"names":["y"]},{"namespaces":["a","b"],"names":["x","y"]}]`,
			[]string{"a/x", "a/y", "b/x", "b/y"},
		},
		"a pattern covers the names": {
			`[{"namespaces":["a"],"names":["x"]},{"namespaces":["a"],"namePattern":"*"}]`,
			[]string{"a/*"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			manifests := charttest.Render(t, customConfigMapsSpec, charttest.SetJSON(customConfigMaps, tc.rules)...)
			grants, setting := customConfigMapGrants(t, manifests)
			got := make([]string, 0, len(grants))
			for grant, verbs := range grants {
				got = append(got, grant)
				if !slices.Equal(verbs, readVerbs) {
					t.Errorf("%s grants %v, want %v", grant, verbs, readVerbs)
				}
			}
			slices.Sort(got)
			slices.Sort(tc.want)
			if !slices.Equal(got, tc.want) {
				t.Errorf("grants %v, want %v", got, tc.want)
			}

			if len(tc.want) == 0 {
				if setting != "" {
					t.Errorf("CUSTOM_CONFIGMAPS = %q without rules", setting)
				}
				return
			}
			// zxporter gets the same rules, and accepts them.
			var gotRules, wantRules any
			if err := json.Unmarshal([]byte(setting), &gotRules); err != nil {
				t.Fatalf("CUSTOM_CONFIGMAPS %q: %v", setting, err)
			}
			if err := json.Unmarshal([]byte(tc.rules), &wantRules); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotRules, wantRules) {
				t.Errorf("CUSTOM_CONFIGMAPS = %s, want %s", setting, tc.rules)
			}
			if _, err := collector.ParseCustomConfigMapRules(setting, "devzero-system"); err != nil {
				t.Errorf("zxporter rejects rules the chart accepts: %v", err)
			}
		})
	}
}

func TestCustomConfigMapsRejectsInvalidRules(t *testing.T) {
	tooLong := strings.Repeat("a", 254)
	for name, tc := range map[string]struct{ rules, want string }{
		"no scope":                       {`[{"namePattern":"x"}]`, "let zxporter read ConfigMaps in the whole cluster"},
		"two scopes":                     {`[{"namespaces":["a"],"allNamespaces":true,"names":["x"]}]`, "set only one of"},
		"a list and a namespace pattern": {`[{"namespaces":["a"],"namespacePattern":"b*","names":["x"]}]`, "set only one of"},
		"a namespace pattern and all": {
			`[{"namespacePattern":"b*","allNamespaces":true,"names":["x"]}]`,
			"set only one of",
		},
		"a dot in a namespace pattern": {`[{"namespacePattern":"b.*","names":["x"]}]`, "may hold only"},
		"no selector":                  {`[{"namespaces":["a"]}]`, "set names, matchLabels or namePattern"},
		"names and a pattern":          {`[{"namespaces":["a"],"names":["x"],"namePattern":"y"}]`, "cannot be combined"},
		"a pattern in names":           {`[{"namespaces":["a"],"names":["x*"]}]`, "Use namePattern"},
		"a malformed name":             {`[{"namespaces":["a"],"names":["a..b"]}]`, "not a ConfigMap name"},
		"a name over 253 characters": {
			`[{"namespaces":["a"],"names":["` + tooLong + `"]}]`,
			"not a ConfigMap name",
		},
		"a label prefix over 253 characters": {
			`[{"namespaces":["a"],"matchLabels":{"` + tooLong + `/a":"b"}}]`,
			"not a valid label",
		},
		"a character class":         {`[{"namespaces":["a"],"namePattern":"[a"}]`, "may hold only"},
		"an invalid label key":      {`[{"namespaces":["a"],"matchLabels":{"a b":"c"}}]`, "not a valid label"},
		"an invalid label value":    {`[{"namespaces":["a"],"matchLabels":{"a":"c d"}}]`, "not a valid label"},
		"a pattern in namespaces":   {`[{"namespaces":["a*"],"names":["x"]}]`, "Use namespacePattern"},
		"zxporter's own namespace":  {`[{"namespaces":["devzero-system"],"names":["x"]}]`, "own namespace"},
		"an empty data key":         {`[{"namespaces":["a"],"names":["x"],"dataKeys":[""]}]`, "empty key"},
		"an unknown field":          {`[{"namespaces":["a"],"names":["x"],"dataKey":["k"]}]`, "dataKey"},
		"the second rule, by index": {`[{"namespaces":["a"],"names":["x"]},{"names":["x"]}]`, "customConfigMaps[1]"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := charttest.TryRender(t, customConfigMapsSpec, charttest.SetJSON(customConfigMaps, tc.rules)...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want one naming %q", err, tc.want)
			}
			if name == "zxporter's own namespace" {
				return // zxporter skips it instead
			}
			if _, err := collector.ParseCustomConfigMapRules(tc.rules, "devzero-system"); err == nil {
				t.Error("zxporter accepts a rule the chart rejects")
			}
		})
	}
}
