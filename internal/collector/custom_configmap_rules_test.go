package collector

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const testOwnNamespace = "devzero-system"

func mustRules(t *testing.T, raw string) *CustomConfigMapRules {
	t.Helper()
	rules, err := ParseCustomConfigMapRules(raw, testOwnNamespace)
	require.NoError(t, err)
	return rules
}

func configMap(namespace, name string, labels, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: labels},
		Data:       data,
	}
}

func TestParseCustomConfigMapRules_Rejects(t *testing.T) {
	for name, tc := range map[string]struct{ raw, want string }{
		"no namespace scope":                 {`[{names: [a]}]`, "set exactly one of"},
		"both namespace scopes":              {`[{namespaces: [x], allNamespaces: true, names: [a]}]`, "set exactly one of"},
		"a namespace pattern with a list":    {`[{namespaces: [x], namespacePattern: "y*", names: [a]}]`, "set exactly one of"},
		"a namespace pattern with all":       {`[{namespacePattern: "y*", allNamespaces: true, names: [a]}]`, "set exactly one of"},
		"a namespace pattern with a dot":     {`[{namespacePattern: "y.*", names: [a]}]`, "may hold only"},
		"no selector":                        {`[{namespaces: [x]}]`, "set names, matchLabels or namePattern"},
		"names with a pattern":               {`[{namespaces: [x], names: [a], namePattern: "b*"}]`, "cannot be combined"},
		"names with labels":                  {`[{namespaces: [x], names: [a], matchLabels: {a: b}}]`, "cannot be combined"},
		"a wildcard as an exact name":        {`[{namespaces: [x], names: ["a*"]}]`, "use namePattern"},
		"a wildcard as a namespace":          {`[{namespaces: ["x*"], names: [a]}]`, "use namespacePattern"},
		"a broken pattern":                   {`[{namespaces: [x], namePattern: "[a"}]`, "may hold only"},
		"an invalid label":                   {`[{namespaces: [x], matchLabels: {"a b": c}}]`, "matchLabels"},
		"an empty data key":                  {`[{namespaces: [x], names: [a], dataKeys: [""]}]`, "empty key"},
		"a misspelled limit":                 {`[{namespaces: [x], names: [a], dataKey: [k]}]`, "unknown field"},
		"a second rule wrong, by its number": {`[{namespaces: [x], names: [a]}, {names: [a]}]`, "rule 2"},
		"not a list":                         {`{namespaces: [x]}`, "parsing"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseCustomConfigMapRules(tc.raw, testOwnNamespace)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestParseCustomConfigMapRules_EmptyInputCollectsNothing(t *testing.T) {
	for _, raw := range []string{"", "  \n", "[]"} {
		rules := mustRules(t, raw)
		assert.True(t, rules.Empty(), "%q", raw)
		assert.Empty(t, rules.watches(), "%q", raw)
		assert.False(t, rules.Selects(configMap("a", "b", nil, nil)), "%q", raw)
	}
}

func TestCustomConfigMapRules_AllowedKeys(t *testing.T) {
	bots := map[string]string{"app": "bots"}
	data := map[string]string{"config.yaml": "a: 1", "other": "x"}
	both := []string{"config.yaml", "other"}

	for name, tc := range map[string]struct {
		raw  string
		cm   *corev1.ConfigMap
		want []string // nil: not selected
	}{
		"exact name in a listed namespace": {`[{namespaces: [x], names: [a]}]`, configMap("x", "a", nil, data), both},
		"exact name in another namespace":  {`[{namespaces: [x], names: [a]}]`, configMap("y", "a", nil, data), nil},
		"exact name in any namespace":      {`[{allNamespaces: true, names: [a]}]`, configMap("y", "a", nil, data), both},
		"pattern":                          {`[{namespaces: [x], namePattern: "*-config"}]`, configMap("x", "bots-config", nil, data), both},
		"pattern anchored at the end":      {`[{namespaces: [x], namePattern: "*-config"}]`, configMap("x", "bots-config-old", nil, data), nil},
		"labels":                           {`[{namespaces: [x], matchLabels: {app: bots}}]`, configMap("x", "a", bots, data), both},
		"labels missing":                   {`[{namespaces: [x], matchLabels: {app: bots}}]`, configMap("x", "a", nil, data), nil},
		"labels and pattern, both match":   {`[{namespaces: [x], matchLabels: {app: bots}, namePattern: "a*"}]`, configMap("x", "ab", bots, data), both},
		"labels match, pattern does not":   {`[{namespaces: [x], matchLabels: {app: bots}, namePattern: "a*"}]`, configMap("x", "b", bots, data), nil},
		"only the listed data keys":        {`[{namespaces: [x], names: [a], dataKeys: [other]}]`, configMap("x", "a", nil, data), []string{"other"}},
		"a listed data key that is absent": {`[{namespaces: [x], names: [a], dataKeys: [gone]}]`, configMap("x", "a", nil, data), []string{}},
		"two rules give the union of keys": {
			`[{namespaces: [x], names: [a], dataKeys: [other]}, {allNamespaces: true, namePattern: "a", dataKeys: [config.yaml]}]`,
			configMap("x", "a", nil, data), both,
		},
		"a rule without dataKeys allows every key": {
			`[{namespaces: [x], names: [a], dataKeys: [other]}, {namespaces: [x], namePattern: "a"}]`,
			configMap("x", "a", nil, data), both,
		},
		"a rule that does not match adds no keys": {
			`[{namespaces: [x], names: [a], dataKeys: [other]}, {namespaces: [y], namePattern: "a"}]`,
			configMap("x", "a", nil, data), []string{"other"},
		},
		"namespace pattern":                        {`[{namespacePattern: "bots-*", names: [a]}]`, configMap("bots-eu", "a", nil, data), both},
		"namespace pattern anchored at the start":  {`[{namespacePattern: "bots-*", names: [a]}]`, configMap("old-bots-eu", "a", nil, data), nil},
		"namespace pattern matches, name does not": {`[{namespacePattern: "bots-*", namePattern: "a*"}]`, configMap("bots-eu", "b", nil, data), nil},
		"a namespace pattern covering zxporter's own namespace": {
			`[{namespacePattern: "devzero-*", namePattern: "*"}]`, configMap(testOwnNamespace, "a", nil, data), nil,
		},
		"zxporter's own namespace": {`[{allNamespaces: true, namePattern: "*"}]`, configMap(testOwnNamespace, "a", nil, data), nil},
		"a cluster token in another namespace": {
			`[{allNamespaces: true, namePattern: "*"}]`,
			configMap("x", "a", nil, map[string]string{"CLUSTER_TOKEN": "t", "other": "x"}), nil,
		},
		"a PAT outside the allowed keys": {
			`[{namespaces: [x], names: [a], dataKeys: [other]}]`,
			configMap("x", "a", nil, map[string]string{"PAT_TOKEN": "t", "other": "x"}), nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			keys, selected := mustRules(t, tc.raw).AllowedKeys(tc.cm)
			assert.Equal(t, tc.want != nil, selected)
			assert.Equal(t, tc.want, keys)
		})
	}
}

func TestCustomConfigMapRules_Watches(t *testing.T) {
	for name, tc := range map[string]struct {
		raw  string
		want []customConfigMapWatch
	}{
		"one per exact name, so that RBAC can match resourceNames": {
			`[{namespaces: [x], names: [a, b]}]`,
			[]customConfigMapWatch{
				{namespace: "x", fieldSelector: "metadata.name=a"},
				{namespace: "x", fieldSelector: "metadata.name=b"},
			},
		},
		"labels are filtered by the API server": {
			`[{allNamespaces: true, matchLabels: {app: bots}}]`,
			[]customConfigMapWatch{{labelSelector: "app=bots"}},
		},
		"a namespace pattern watches the cluster, by exact name": {
			`[{namespacePattern: "bots-*", names: [a]}]`,
			[]customConfigMapWatch{{fieldSelector: "metadata.name=a"}},
		},
		"two patterns in one namespace share a watch": {
			`[{namespaces: [x], namePattern: "a*"}, {namespaces: [x, z], namePattern: "b*"}]`,
			[]customConfigMapWatch{{namespace: "x"}, {namespace: "z"}},
		},
		"none in zxporter's own namespace": {
			`[{namespaces: [devzero-system, x], names: [a]}]`,
			[]customConfigMapWatch{{namespace: "x", fieldSelector: "metadata.name=a"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, mustRules(t, tc.raw).watches())
		})
	}
}
