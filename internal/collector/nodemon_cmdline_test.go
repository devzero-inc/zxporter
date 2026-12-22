package collector

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A nodemon released before the command line was dropped still serves
// raw_cmdline and java_command. This controller must not forward either to
// dakr, while keeping the runtime, version and parsed flags.
func TestProcessContainerMetrics_OldNodemonCommandLineNeverReachesTheSnapshot(t *testing.T) {
	const planted = "hunter2-planted"
	oldJVM := `{"pod":"web-0","namespace":"default","container":"app",
		"java_command":"app.jar --token=` + planted + `","java_version":"17.0.9",
		"heap_max_size_bytes":536870912,
		"flags_extracted":{"xmx_bytes":536870912},"flag_sources":{"xmx_bytes":"JAVA_TOOL_OPTIONS"},
		"raw_cmdline":"java -Ddb.password=` + planted + ` -jar app.jar"}`
	oldRuntime := `{"runtime":"python","pod":"web-0","namespace":"default","container":"app",
		"version":"3.12.1","version_source":"env","raw_cmdline":"python3 app.py --db-password=` + planted + `"}`

	var jvm NodemonJVMMetrics
	require.NoError(t, json.Unmarshal([]byte(oldJVM), &jvm))
	var rt NodemonRuntimeProcessMetrics
	require.NoError(t, json.Unmarshal([]byte(oldRuntime), &rt))

	c := &ContainerResourceCollector{
		batchChan: make(chan CollectedResource, 1),
		logger:    logr.Discard(),
		throttle:  throttleTracker{lastEmitted: make(map[string]time.Time)},
	}
	c.processContainerMetrics(testPod("default", "web-0", "node-a", "app"), containerMetricsFor("app"),
		nil, nil, nil, JVMMetricsFromNodemon(jvm), RuntimeProcessesFromNodemon([]NodemonRuntimeProcessMetrics{rt}), 0)

	var res CollectedResource
	select {
	case res = <-c.batchChan:
	case <-time.After(time.Second):
		t.Fatal("expected the container metric to be emitted")
	}
	wire, err := json.Marshal(res.Object)
	require.NoError(t, err)

	assert.NotContains(t, string(wire), planted)
	assert.NotContains(t, string(wire), "app.jar")
	var snap map[string]any
	require.NoError(t, json.Unmarshal(wire, &snap))
	assert.Equal(t, "17.0.9", snap["jvmJavaVersion"])
	assert.JSONEq(t, `{"xmx_bytes":536870912}`, snap["jvmFlagsExtractedJson"].(string))
	assert.JSONEq(t, `{"xmx_bytes":"JAVA_TOOL_OPTIONS"}`, snap["jvmFlagSourcesJson"].(string))
	assert.Equal(t, []any{map[string]any{"runtime": "python", "version": "3.12.1", "versionSource": "env"}}, snap["runtimeProcesses"])
}
