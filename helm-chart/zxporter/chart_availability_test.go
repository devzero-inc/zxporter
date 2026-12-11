package zxporter_test

import (
	"fmt"
	"testing"

	"github.com/devzero-inc/zxporter/helm-chart/internal/charttest"
)

// TestAvailability pins the controller's replica count, memory request and
// PodDisruptionBudget together: whatever the replica count, the PDB must let a
// node drain evict a controller pod.
func TestAvailability(t *testing.T) {
	tests := []struct {
		name         string
		args         []string
		wantReplicas string
		wantMemory   string
		// wantPDB is the PDB spec's budget fields ("null" for an explicit null,
		// "absent" for a missing key); nil means no PDB.
		wantPDB map[string]string
	}{
		{
			name:         "defaults run one replica whose eviction the PDB allows",
			wantReplicas: "1",
			wantMemory:   "512Mi",
			wantPDB:      map[string]string{"maxUnavailable": "1", "minAvailable": "null"},
		},
		{
			name:         "high availability runs two replicas and keeps one through a drain",
			args:         charttest.Set("highAvailability.enabled=true"),
			wantReplicas: "2",
			wantMemory:   "512Mi",
			wantPDB:      map[string]string{"minAvailable": "1", "maxUnavailable": "null"},
		},
		{
			name:         "an explicit maxUnavailable is kept with one replica",
			args:         charttest.Set("highAvailability.podDisruptionBudget.maxUnavailable=2"),
			wantReplicas: "1",
			wantMemory:   "512Mi",
			wantPDB:      map[string]string{"maxUnavailable": "2", "minAvailable": "null"},
		},
		{
			name:         "an explicit zero maxUnavailable blocks eviction of the one replica",
			args:         charttest.Set("highAvailability.podDisruptionBudget.maxUnavailable=0"),
			wantReplicas: "1",
			wantMemory:   "512Mi",
			wantPDB:      map[string]string{"maxUnavailable": "0", "minAvailable": "null"},
		},
		{
			name:         "a null maxUnavailable falls back to allowing the eviction",
			args:         charttest.Set("highAvailability.podDisruptionBudget.maxUnavailable=null"),
			wantReplicas: "1",
			wantMemory:   "512Mi",
			wantPDB:      map[string]string{"maxUnavailable": "1", "minAvailable": "null"},
		},
		{
			name:         "a null podDisruptionBudget renders none",
			args:         charttest.Set("highAvailability.podDisruptionBudget=null"),
			wantReplicas: "1",
			wantMemory:   "512Mi",
		},
		{
			name:         "a disabled podDisruptionBudget renders none with high availability",
			args:         charttest.Set("highAvailability.enabled=true", "highAvailability.podDisruptionBudget.enabled=false"),
			wantReplicas: "2",
			wantMemory:   "512Mi",
		},
		{
			name:         "the memory request is overridable",
			args:         charttest.Set("resources.requests.memory=4Gi"),
			wantReplicas: "1",
			wantMemory:   "4Gi",
			wantPDB:      map[string]string{"maxUnavailable": "1", "minAvailable": "null"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := charttest.Objects(t, charttest.Render(t, topologySpreadSpec, tt.args...))

			var deployment, pdb map[string]any
			for _, o := range objects {
				if o.FromSubchart() {
					continue
				}
				switch charttest.Describe(o.Doc) {
				case "Deployment/devzero-zxporter-controller-manager":
					deployment = o.Doc
				case "PodDisruptionBudget/devzero-zxporter-devzero-zxporter-pdb":
					pdb = o.Doc
				}
			}
			if deployment == nil {
				t.Fatal("no controller-manager Deployment rendered")
			}

			spec := deployment["spec"].(map[string]any)
			if got := fmt.Sprint(spec["replicas"]); got != tt.wantReplicas {
				t.Errorf("replicas = %s, want %s", got, tt.wantReplicas)
			}
			manager := managerContainer(t, spec)
			if got := charttest.StringMap(manager, "resources", "requests")["memory"]; got != tt.wantMemory {
				t.Errorf("memory request = %q, want %q", got, tt.wantMemory)
			}
			if limits := charttest.StringMap(manager, "resources", "limits"); len(limits) > 0 {
				t.Errorf("limits = %v, want none", limits)
			}

			if tt.wantPDB == nil {
				if pdb != nil {
					t.Fatalf("got PDB %v, want none", pdb["spec"])
				}
				return
			}
			if pdb == nil {
				t.Fatal("no PDB rendered")
			}
			// The budget field the mode does not use is rendered as an explicit
			// null so an apply clears it from a live PDB; the API server rejects
			// one that sets both.
			got := map[string]string{}
			for _, key := range []string{"minAvailable", "maxUnavailable"} {
				v, ok := pdb["spec"].(map[string]any)[key]
				switch {
				case !ok:
					got[key] = "absent"
				case v == nil:
					got[key] = "null"
				default:
					got[key] = fmt.Sprint(v)
				}
			}
			if fmt.Sprint(got) != fmt.Sprint(tt.wantPDB) {
				t.Errorf("PDB budget = %v, want %v", got, tt.wantPDB)
			}
		})
	}
}

func managerContainer(t *testing.T, deploymentSpec map[string]any) map[string]any {
	t.Helper()
	podSpec := deploymentSpec["template"].(map[string]any)["spec"].(map[string]any)
	for _, c := range podSpec["containers"].([]any) {
		if container := c.(map[string]any); container["name"] == "manager" {
			return container
		}
	}
	t.Fatal("no manager container")
	return nil
}
