package collector

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/devzero-inc/zxporter/internal/nodemon"
)

// The Go env travels nodemon -> zxporter -> dakr as JSON through three structs
// in two packages; this pins each hop's keys against nodemon's own type.
func TestRuntimeProcessesFromNodemon_CarriesGoEnvFromNodemonIntoTheSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name  string
		goEnv *nodemon.GoEnv
		want  string
	}{
		{
			name:  "both values",
			goEnv: &nodemon.GoEnv{GOMEMLIMIT: "1800MiB", GOGC: "off"},
			want:  `[{"runtime":"go","version":"go1.26.0","goEnv":{"GOMEMLIMIT":"1800MiB","GOGC":"off"}}]`,
		},
		{
			name:  "environ read, neither set",
			goEnv: &nodemon.GoEnv{},
			want:  `[{"runtime":"go","version":"go1.26.0","goEnv":{}}]`,
		},
		{
			name:  "environ unreadable: same payload as before goEnv existed",
			goEnv: nil,
			want:  `[{"runtime":"go","version":"go1.26.0"}]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fromNodemon, err := json.Marshal(nodemon.RuntimeProcessMetric{
				Runtime: "go", Version: "go1.26.0", GoEnv: tc.goEnv,
			})
			require.NoError(t, err)
			var received NodemonRuntimeProcessMetrics
			require.NoError(t, json.Unmarshal(fromNodemon, &received))

			toDakr, err := json.Marshal(RuntimeProcessesFromNodemon([]NodemonRuntimeProcessMetrics{received}))
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(toDakr))
		})
	}
}
