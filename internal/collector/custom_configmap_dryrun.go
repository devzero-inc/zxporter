package collector

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

// CustomConfigMapDryRunCommand is the manager's subcommand for
// RunCustomConfigMapDryRun.
const CustomConfigMapDryRunCommand = "custom-configmap-dry-run"

const customConfigMapDryRunUsage = `Prints exactly what zxporter would send for one ConfigMap. Reads two local
files and contacts neither the cluster nor DevZero.

  %s --rules values.yaml --configmap configmap.yaml

`

// RunCustomConfigMapDryRun shows a user what their rules would send for a
// ConfigMap file (kubectl get configmap -o yaml). It uses the collector's own
// rules and sanitizer. It returns the process exit code: 0 also when no rule
// selects the ConfigMap, which it says on errOut.
func RunCustomConfigMapDryRun(args []string, out, errOut io.Writer) int {
	flags := flag.NewFlagSet(CustomConfigMapDryRunCommand, flag.ContinueOnError)
	flags.SetOutput(errOut)
	rulesPath := flags.String("rules", "", "Helm values file with zxporter.customConfigMaps, or a file with only that list")
	configMapPath := flags.String("configmap", "", "ConfigMap manifest, YAML or JSON")
	ownNamespace := flags.String("zxporter-namespace", "devzero-system", "namespace zxporter runs in, which it never collects from")
	flags.Usage = func() {
		fmt.Fprintf(errOut, customConfigMapDryRunUsage, CustomConfigMapDryRunCommand) //nolint:errcheck
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *rulesPath == "" || *configMapPath == "" {
		flags.Usage()
		return 2
	}
	if err := customConfigMapDryRun(*rulesPath, *configMapPath, *ownNamespace, out, errOut); err != nil {
		fmt.Fprintln(errOut, "error:", err) //nolint:errcheck
		return 1
	}
	return 0
}

func customConfigMapDryRun(rulesPath, configMapPath, ownNamespace string, out, errOut io.Writer) error {
	rawRules, err := os.ReadFile(rulesPath)
	if err != nil {
		return fmt.Errorf("reading rules: %w", err)
	}
	if rawRules, err = customConfigMapRulesFromValues(rawRules); err != nil {
		return err
	}
	rules, err := ParseCustomConfigMapRules(string(rawRules), ownNamespace)
	if err != nil {
		return err
	}
	if rules.Empty() {
		return errors.New("no rules found: expected a list, or Helm values with zxporter.customConfigMaps")
	}

	rawConfigMap, err := os.ReadFile(configMapPath)
	if err != nil {
		return fmt.Errorf("reading ConfigMap: %w", err)
	}
	var cm corev1.ConfigMap
	if err := yaml.Unmarshal(rawConfigMap, &cm); err != nil {
		return fmt.Errorf("parsing ConfigMap: %w", err)
	}
	if cm.Kind != "ConfigMap" || cm.Name == "" || cm.Namespace == "" {
		return errors.New("the --configmap file must hold one ConfigMap with a name and a namespace")
	}

	keys, selected := rules.AllowedKeys(&cm)
	if !selected {
		reason := "no rule selects it"
		switch {
		case cm.Namespace == ownNamespace:
			reason = "it is in zxporter's own namespace, which is never collected"
		case holdsClusterToken(&cm):
			reason = "it holds a DevZero token, so it is never collected"
		}
		_, err := fmt.Fprintf(errOut, "Nothing would be sent for %s/%s: %s.\n", cm.Namespace, cm.Name, reason)
		return err
	}
	payload, err := SanitizeCustomConfigMap(&cm, keys)
	if err != nil {
		return err
	}
	raw, err := marshalCustomConfigMap(payload)
	if err != nil {
		return err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", "  "); err != nil {
		return fmt.Errorf("formatting output: %w", err)
	}
	pretty.WriteByte('\n')
	_, err = out.Write(pretty.Bytes())
	return err
}

// customConfigMapRulesFromValues accepts Helm values, of this chart or of one
// that wraps it (zxporter.zxporter.customConfigMaps), or the bare list.
func customConfigMapRulesFromValues(raw []byte) ([]byte, error) {
	var node interface{}
	if err := yaml.Unmarshal(raw, &node); err != nil {
		return nil, fmt.Errorf("parsing rules: %w", err)
	}
	for {
		values, ok := node.(map[string]interface{})
		if !ok {
			break
		}
		if list, found := values["customConfigMaps"]; found {
			node = list
			break
		}
		node = values["zxporter"]
	}
	if node == nil {
		return nil, nil
	}
	return yaml.Marshal(node)
}
