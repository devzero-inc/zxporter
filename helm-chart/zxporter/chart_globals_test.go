package zxporter_test

import (
	"testing"

	"github.com/devzero-inc/zxporter/helm-chart/internal/charttest"
)

// envConfig returns the data of the ConfigMap that carries KUBE_CONTEXT_NAME.
func envConfig(t *testing.T, args ...string) map[string]string {
	t.Helper()
	for _, obj := range charttest.Objects(t, charttest.Render(t, platformSpec, args...)) {
		if obj.Doc["kind"] != "ConfigMap" {
			continue
		}
		if data := charttest.StringMap(obj.Doc, "data"); data["KUBE_CONTEXT_NAME"] != "" {
			return data
		}
	}
	t.Fatal("no ConfigMap carries KUBE_CONTEXT_NAME")
	return nil
}

// The dz-platform umbrella sets the cluster's identity once, under global.*.
// A value set on zxporter itself is an explicit choice and wins over it; the
// global applies only where zxporter's own key is empty, and the built-in
// production dakr only where both are. So zxporter.dakrUrl must default to
// empty: a production default there would shadow every umbrella's global.
func TestGlobalClusterIdentity(t *testing.T) {
	const own, global = "https://own.example", "https://dakr.example"
	for _, tc := range []struct {
		name          string
		args          []string
		context, dakr string
	}{
		{"neither: built-in dakr", nil, "test-cluster", "https://dakr.devzero.io"},
		{"global only: global", charttest.Set("zxporter.kubeContextName=", "global.clusterName=umbrella", "global.dakrUrl="+global), "umbrella", global},
		{"component only: component", charttest.Set("zxporter.dakrUrl=" + own), "test-cluster", own},
		{"both: component", charttest.Set("global.clusterName=umbrella", "zxporter.dakrUrl="+own, "global.dakrUrl="+global), "test-cluster", own},
		{"empty globals: chart values", charttest.Set("global.clusterName=", "global.dakrUrl="), "test-cluster", "https://dakr.devzero.io"},
		{"empty component: global", charttest.Set("zxporter.dakrUrl=", "global.dakrUrl="+global), "test-cluster", global},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := envConfig(t, tc.args...)
			if data["KUBE_CONTEXT_NAME"] != tc.context || data["DAKR_URL"] != tc.dakr {
				t.Errorf("KUBE_CONTEXT_NAME=%q DAKR_URL=%q, want %q %q", data["KUBE_CONTEXT_NAME"], data["DAKR_URL"], tc.context, tc.dakr)
			}
		})
	}

	_, err := charttest.TryRender(t, platformSpec, charttest.Set("zxporter.kubeContextName=", "global.clusterName=")...)
	if err == nil {
		t.Error("rendered with neither zxporter.kubeContextName nor global.clusterName")
	}
}

// A tag the chart always printed verbatim keeps rendering verbatim, including
// the scalars Helm's default would treat as empty.
func TestImageTagScalars(t *testing.T) {
	for _, tc := range []struct{ tag, want string }{
		{"0", "public.ecr.aws/devzeroinc/zxporter:0"},
		{"false", "public.ecr.aws/devzeroinc/zxporter:false"},
	} {
		for name, templates := range charttest.PodTemplates(charttest.Objects(t, charttest.Render(t, platformSpec, "--set", "image.tag="+tc.tag)), true) {
			if name == crdAdoptionJob {
				continue // runs the kubectl image, not image.*
			}
			if got := charttest.Images(templates); len(got) != 1 || got[0] != tc.want {
				t.Errorf("%s with image.tag=%s: images %v, want [%s]", name, tc.tag, got, tc.want)
			}
		}
	}
}

// The umbrella's global.imageRegistry and global.imagePullSecrets reach every
// pod this chart renders. The bundled nodemon is covered in its own package.
func TestImageGlobals(t *testing.T) {
	charttest.AssertImageGlobals(t, platformSpec, charttest.ImageGlobals{
		PullSecretsKey: "imagePullSecrets",
		OwnChartOnly:   true,
	})
}
