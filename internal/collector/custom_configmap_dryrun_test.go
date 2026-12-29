package collector

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func dryRun(t *testing.T, rules, configMap string) (code int, out, errOut string) {
	t.Helper()
	dir := t.TempDir()
	rulesPath, cmPath := filepath.Join(dir, "rules.yaml"), filepath.Join(dir, "cm.yaml")
	require.NoError(t, os.WriteFile(rulesPath, []byte(rules), 0o600))
	require.NoError(t, os.WriteFile(cmPath, []byte(configMap), 0o600))
	var stdout, stderr bytes.Buffer
	code = RunCustomConfigMapDryRun([]string{"--rules", rulesPath, "--configmap", cmPath}, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestCustomConfigMapDryRun_PrintsWhatTheCollectorSends(t *testing.T) {
	cm := botsConfig("1", "max: 3\npassword: hunter2\n")
	cm.Kind, cm.APIVersion = "ConfigMap", "v1"
	manifest, err := yaml.Marshal(cm)
	require.NoError(t, err)
	h := newCustomConfigMapHarness(t, patternRule, cm)
	_, sent := h.processed()
	require.Len(t, sent, 1)

	for name, rules := range map[string]string{
		"a bare list":            patternRule,
		"the chart's values":     "zxporter:\n  customConfigMaps: " + patternRule,
		"a wrapping chart's too": "zxporter:\n  zxporter:\n    customConfigMaps: " + patternRule,
	} {
		t.Run(name, func(t *testing.T) {
			code, out, errOut := dryRun(t, rules, string(manifest))
			assert.Zero(t, code)
			assert.Empty(t, errOut)
			assert.JSONEq(t, string(sent[0].Object.(json.RawMessage)), out)
		})
	}
}

func TestCustomConfigMapDryRun_ExplainsWhyNothingIsSent(t *testing.T) {
	const everything = `[{allNamespaces: true, namePattern: "*-config"}]`
	for name, tc := range map[string]struct {
		rules, configMap string
		code             int
		want             string
	}{
		"not selected":        {everything, "kind: ConfigMap\nmetadata: {name: other, namespace: x}", 0, "no rule selects it"},
		"own namespace":       {everything, "kind: ConfigMap\nmetadata: {name: a-config, namespace: devzero-system}", 0, "own namespace"},
		"cluster token":       {everything, "kind: ConfigMap\nmetadata: {name: a-config, namespace: x}\ndata: {CLUSTER_TOKEN: x}", 0, "DevZero token"},
		"no rules":            {"zxporter: {logLevel: info}", "kind: ConfigMap", 1, "no rules found"},
		"an invalid rule":     {"[{names: [a]}]", "kind: ConfigMap", 1, "rule 1"},
		"not a ConfigMap":     {everything, "kind: Secret\nmetadata: {name: a-config, namespace: x}", 1, "must hold one ConfigMap"},
		"without a namespace": {everything, "kind: ConfigMap\nmetadata: {name: a-config}", 1, "a namespace"},
	} {
		t.Run(name, func(t *testing.T) {
			code, out, errOut := dryRun(t, tc.rules, tc.configMap)
			assert.Equal(t, tc.code, code)
			assert.Empty(t, out)
			assert.Contains(t, errOut, tc.want)
		})
	}
}
