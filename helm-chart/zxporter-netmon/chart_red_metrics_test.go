package zxporternetmon_test

import (
	"fmt"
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
			container := netmonContainer(t, tc.args...)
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

func netmonContainer(t *testing.T, args ...string) map[string]any {
	t.Helper()
	for _, obj := range charttest.Objects(t, charttest.Render(t, platformSpec, args...)) {
		if obj.Doc["kind"] == "DaemonSet" {
			spec := obj.Doc["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
			return spec["containers"].([]any)[0].(map[string]any)
		}
	}
	t.Fatal("no DaemonSet rendered")
	return nil
}

// An upgrade to a chart with request metrics on by default must not lower what a release
// raised under `resources`: Argo CD shows no NOTES.txt, so nothing would say it had.
func TestCustomResourcesSurviveRequestMetrics(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want map[string]map[string]string
	}{
		{
			"a raised memory limit is kept",
			charttest.Set("resources.limits.memory=1Gi"),
			map[string]map[string]string{
				"limits":   {"cpu": "300m", "memory": "1Gi"},
				"requests": {"cpu": "50m", "memory": "64Mi"},
			},
		},
		{
			"values below what request metrics need are raised to it",
			charttest.Set("resources.limits.memory=200Mi", "resources.requests.cpu=10m"),
			map[string]map[string]string{
				"limits":   {"cpu": "300m", "memory": "384Mi"},
				"requests": {"cpu": "50m", "memory": "64Mi"},
			},
		},
		{
			"quantities in other units are compared by value",
			charttest.Set("resources.limits.memory=400M", "resources.limits.cpu=0.5", "resources.requests.memory=0.125Gi"),
			map[string]map[string]string{
				"limits":   {"cpu": "0.5", "memory": "384Mi"},
				"requests": {"cpu": "50m", "memory": "0.125Gi"},
			},
		},
		{
			"a value only resources sets is kept",
			charttest.Set("resources.limits.ephemeral-storage=1Gi"),
			map[string]map[string]string{
				"limits": {"cpu": "300m", "memory": "384Mi", "ephemeral-storage": "1Gi"},
			},
		},
		{
			"containerRedMetricsResources, once customized, is used as set",
			charttest.Set("resources.limits.memory=1Gi", "containerRedMetricsResources.limits.memory=200Mi"),
			map[string]map[string]string{
				"limits": {"cpu": "300m", "memory": "200Mi"},
			},
		},
		{
			"with request metrics off, resources is used as set",
			charttest.Set("resources.limits.memory=96Mi", "config.containerRedMetrics=false"),
			map[string]map[string]string{
				"limits": {"cpu": "100m", "memory": "96Mi"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resources := netmonContainer(t, tc.args...)["resources"].(map[string]any)
			for key, want := range tc.want {
				got := resources[key].(map[string]any)
				if len(got) != len(want) {
					t.Errorf("%s = %v, want %v", key, got, want)
				}
				for name, value := range want {
					if fmt.Sprint(got[name]) != value {
						t.Errorf("%s.%s = %v, want %s", key, name, got[name], value)
					}
				}
			}
		})
	}
}

// Helm prints NOTES.txt on an install or upgrade. The default values print nothing, which
// also fails if the helpers' copy of the default resources drifts from values.yaml.
func TestNotesExplainHowCustomResourcesAreUsed(t *testing.T) {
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

	const (
		merged  = "uses the higher of each value in `resources` and"
		ignored = "only `containerRedMetricsResources` is used"
		optOut  = "and `config.tlsCoverage=false` too if it is on"
	)
	cases := []struct {
		name string
		args []string
		want []string
	}{
		{"default values", nil, nil},
		{"customized resources", charttest.Set("resources.limits.memory=1Gi"), []string{merged, optOut}},
		{
			"both blocks customized",
			charttest.Set("resources.limits.memory=1Gi", "containerRedMetricsResources.limits.memory=1Gi"),
			[]string{ignored, optOut},
		},
		{
			"customized resources with request metrics off",
			charttest.Set("resources.limits.memory=1Gi", "config.containerRedMetrics=false"),
			nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := charttest.Render(t, charttest.Spec{ChartDir: dir}, tc.args...)
			if !strings.Contains(out, "kind: Notes") {
				t.Fatal("the notes were not rendered")
			}
			for _, text := range []string{merged, ignored, optOut} {
				if got, want := strings.Contains(out, text), slices.Contains(tc.want, text); got != want {
					t.Errorf("notes contain %q = %v, want %v\n%s", text, got, want, out)
				}
			}
		})
	}
}
