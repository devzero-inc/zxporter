package zxporternodemon_test

import (
	"encoding/json"
	"testing"

	"github.com/devzero-inc/zxporter/helm-chart/internal/charttest"
)

// Every nodemon DaemonSet rolls out with maxUnavailable 10% and maxSurge 0 by
// default. With the Kubernetes default of 1, two Pending pods stalled a
// 185-node rollout at 155 updated. Overrides merge into the default, and an
// OnDelete override must drop the merged-in rollingUpdate block.
func TestUpdateStrategy(t *testing.T) {
	const rolling10 = `{"rollingUpdate":{"maxSurge":0,"maxUnavailable":"10%"},"type":"RollingUpdate"}`
	for _, tc := range []struct {
		name string
		args []string
		want string // JSON of spec.updateStrategy; "" means the field is absent
	}{
		{"10% unavailable, no surge by default", nil, rolling10},
		{"a maxUnavailable override keeps maxSurge 0", charttest.Set("updateStrategy.rollingUpdate.maxUnavailable=3"),
			`{"rollingUpdate":{"maxSurge":0,"maxUnavailable":3},"type":"RollingUpdate"}`},
		{"OnDelete drops the default rollingUpdate", charttest.Set("updateStrategy.type=OnDelete"),
			`{"type":"OnDelete"}`},
		{"null leaves the Kubernetes default", charttest.Set("updateStrategy=null"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The default render has all three DaemonSets (CPU, GPU Operator,
			// GPU default runtime); each one must carry the strategy.
			daemonSets := 0
			for _, obj := range charttest.Objects(t, charttest.Render(t, platformSpec, tc.args...)) {
				if obj.Doc["kind"] != "DaemonSet" {
					continue
				}
				daemonSets++
				spec, _ := obj.Doc["spec"].(map[string]any)
				got := ""
				if strategy, ok := spec["updateStrategy"]; ok {
					b, err := json.Marshal(strategy)
					if err != nil {
						t.Fatal(err)
					}
					got = string(b)
				}
				if got != tc.want {
					t.Errorf("%s: updateStrategy = %s, want %s", charttest.Describe(obj.Doc), got, tc.want)
				}
			}
			if daemonSets != 3 {
				t.Fatalf("rendered %d DaemonSets, want 3 (nodemon, -gpu, -gpu-default-runtime)", daemonSets)
			}
		})
	}
}
