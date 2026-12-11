package zxporter_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"text/template"

	"github.com/devzero-inc/zxporter/helm-chart/internal/charttest"
)

// The controller, the CRD-adoption hook and the bundled nodemon DaemonSets all
// have to carry a seccomp profile for the release to install where one is
// enforced.
func TestEveryPodRunsUnderAnAdmissibleSeccompProfile(t *testing.T) {
	charttest.AssertSeccompProfiles(t, platformSpec, []string{
		"Deployment/devzero-zxporter-controller-manager",
		"Job/release-zxporter-crd-adopt",
		"DaemonSet/zxporter-nodemon",
		"DaemonSet/zxporter-nodemon-gpu",
	})
}

// TestEveryBundledPodRunsUnderAnAdmissibleSeccompProfile checks the manifest
// bundles make build-installer commits under dist/. The curl installer and
// DevZero's in-app operator update apply those, not this chart, and their
// controller Deployment comes from config/manager rather than the chart's
// template, so the chart test above does not cover them.
func TestEveryBundledPodRunsUnderAnAdmissibleSeccompProfile(t *testing.T) {
	const distDir = "../../dist"
	const controller = "Deployment/devzero-zxporter-controller-manager"
	const nodemon = "DaemonSet/zxporter-nodemon"

	bundles := map[string][]string{"zxporter.yaml": {controller}}
	for _, variant := range []string{"", "-gcp", "-lowpriv", "-gcp-lowpriv"} {
		bundles["nodemon"+variant+".yaml"] = []string{nodemon}
		for _, prefix := range []string{"install", "backend-install", "installer_updater"} {
			bundles[prefix+variant+".yaml"] = []string{controller, nodemon}
		}
	}

	// Bundles with no pods. Any other file make build-installer adds must
	// join the table above.
	podless := map[string]bool{"collection_bundle.yaml": true, "env_configmap.yaml": true}
	onDisk, err := filepath.Glob(filepath.Join(distDir, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range onDisk {
		name := filepath.Base(path)
		if _, ok := bundles[name]; !ok && !podless[name] {
			t.Errorf("dist/%s is not in this test's table", name)
		}
	}

	for name, want := range bundles {
		t.Run(name, func(t *testing.T) {
			content, err := os.ReadFile(filepath.Join(distDir, name))
			if err != nil {
				t.Fatal(err)
			}
			// dakr fills these placeholders with text/template before serving
			// a bundle; some are unquoted, so the raw file is not valid YAML.
			bundle, err := template.New(name).Option("missingkey=error").Parse(string(content))
			if err != nil {
				t.Fatal(err)
			}
			var rendered strings.Builder
			if err := bundle.Execute(&rendered, map[string]string{
				"zxporter_namespace": "devzero-system",
				"cluster_token":      "token",
				"api_url":            "https://dakr.example.com",
				"k8s_provider":       "aws",
				"kube_context_name":  "test",
			}); err != nil {
				t.Fatal(err)
			}
			charttest.AssertObjectsSeccompProfiles(t, charttest.Objects(t, rendered.String()), want)
		})
	}
}
