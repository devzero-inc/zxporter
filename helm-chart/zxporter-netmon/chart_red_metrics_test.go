package zxporternetmon_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devzero-inc/zxporter/helm-chart/internal/charttest"
)

// Request metrics are on unless turned off, and turning them on must not make the pod
// reserve more of the node: a full node would then refuse it.
func TestRequestMetricsAreOnByDefaultWithoutReservingMore(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		wantFlag   bool
		wantLimits map[string]string
	}{
		{"by default", nil, true, map[string]string{"cpu": "300m", "memory": "384Mi"}},
		{
			"turned off",
			[]string{"--set", "config.containerRedMetrics=false"},
			false,
			map[string]string{"cpu": "100m", "memory": "128Mi"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var container map[string]any
			for _, obj := range charttest.Objects(t, charttest.Render(t, platformSpec, tc.args...)) {
				if obj.Doc["kind"] == "DaemonSet" {
					spec := obj.Doc["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
					container = spec["containers"].([]any)[0].(map[string]any)
				}
			}
			if container == nil {
				t.Fatal("no DaemonSet rendered")
			}
			if got := slices.Contains(container["args"].([]any), any("-container-red-metrics")); got != tc.wantFlag {
				t.Errorf("-container-red-metrics passed = %v, want %v", got, tc.wantFlag)
			}
			for key, want := range map[string]map[string]string{
				"limits":   tc.wantLimits,
				"requests": {"cpu": "50m", "memory": "64Mi"},
			} {
				got := container["resources"].(map[string]any)[key].(map[string]any)
				for name, value := range want {
					if got[name] != value {
						t.Errorf("%s.%s = %v, want %s", key, name, got[name], value)
					}
				}
			}
		})
	}
}

func TestNotesWarnAboutUnusedResources(t *testing.T) {
	// Helm prints NOTES.txt only on an install or upgrade, which older versions refuse
	// without a cluster. Render the same text into a manifest of a copy of the chart.
	charttest.Render(t, platformSpec) // builds the chart's dependencies first
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(".")); err != nil {
		t.Fatal(err)
	}
	// charts/ came along, and the lock's relative path does not resolve from here.
	if err := os.Remove(filepath.Join(dir, "Chart.lock")); err != nil {
		t.Fatal(err)
	}
	notes, err := os.ReadFile("templates/NOTES.txt")
	if err != nil {
		t.Fatal(err)
	}
	manifest := "kind: Notes\napiVersion: v1\nmetadata: {name: notes}\ntext: " +
		strings.NewReplacer("{{- ", "{{ ", " . }}", " . | toJson }}").Replace(string(notes))
	if err := os.WriteFile(filepath.Join(dir, "templates", "notes.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		args []string
		want bool
	}{
		{"default values", nil, false},
		{"customized resources", charttest.Set("resources.limits.memory=1Gi"), true},
		{
			"customized resources with request metrics off",
			charttest.Set("resources.limits.memory=1Gi", "config.containerRedMetrics=false"),
			false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := charttest.Render(t, charttest.Spec{ChartDir: dir}, tc.args...)
			if !strings.Contains(out, "kind: Notes") {
				t.Fatal("the notes were not rendered")
			}
			if got := strings.Contains(out, "WARNING: this release customizes `resources`"); got != tc.want {
				t.Errorf("warned = %v, want %v", got, tc.want)
			}
		})
	}
}
