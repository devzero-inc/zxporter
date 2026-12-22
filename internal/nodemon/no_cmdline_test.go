package nodemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const planted = "hunter2-planted"

// buildSecretBearingProcs writes a Java and a Python process whose argv and
// env carry planted, next to the flags and version that must still be served.
func buildSecretBearingProcs(t *testing.T) (procRoot string, idx *PodContainerIndex) {
	t.Helper()
	procRoot = t.TempDir()
	javaID := buildFakeProcTree(t, procRoot, 100, javaComm)
	pythonID := buildFakeProcTree(t, procRoot, 300, "python3")

	javaDir := filepath.Join(procRoot, strconv.Itoa(100))
	require.NoError(t, os.WriteFile(filepath.Join(javaDir, "cmdline"),
		[]byte("java\x00-Xms64m\x00-Ddb.password="+planted+"\x00-jar\x00app.jar\x00--token="+planted+"\x00"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(javaDir, "environ"),
		[]byte("JAVA_TOOL_OPTIONS=-Xmx512m -Dapi.key="+planted+"\x00JAVA_VERSION=17.0.9\x00SECRET="+planted+"\x00"), 0o644))

	pythonDir := filepath.Join(procRoot, strconv.Itoa(300))
	require.NoError(t, os.WriteFile(filepath.Join(pythonDir, "cmdline"),
		[]byte("python3\x00app.py\x00--db-password="+planted+"\x00"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(pythonDir, "environ"),
		[]byte("PYTHON_VERSION=3.12.1\x00SECRET="+planted+"\x00"), 0o644))

	idx = &PodContainerIndex{containerMap: map[string]containerInfo{
		javaID:   {Pod: "java-app", Namespace: "default", Container: "app"},
		pythonID: {Pod: "python-app", Namespace: "default", Container: "app"},
	}}
	return procRoot, idx
}

func serveGET(t *testing.T, h http.Handler) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	return rec.Body.String()
}

// No route that serves runtime or JVM data may carry a process's arguments or
// environment, while the sizing inputs derived from them still arrive.
func TestRuntimeRoutes_ServeNoCommandLineButKeepSizingInputs(t *testing.T) {
	procRoot, idx := buildSecretBearingProcs(t)

	runtime := NewRuntimeCollector("node-1", idx, testr.New(t))
	runtime.procRoot = procRoot
	runtime.Collect(context.Background())

	jvm := NewJVMCollector("node-1", idx, testr.New(t))
	jvm.procRoot = procRoot
	jvm.Collect(context.Background())

	bodies := map[string]string{
		"/container/runtime-metrics": serveGET(t, NewRuntimeMetricsHandler(runtime, logr.Discard(), 0)),
		"/container/jvm-metrics":     serveGET(t, NewJVMMetricsHandler(jvm, logr.Discard(), 0)),
		"/v2/container/snapshot":     serveGET(t, NewContainerSnapshotHandler(&fakeContainerSnapshotQuerier{status: SnapshotSectionStatus{State: SnapshotStateReady}}, runtime, logr.Discard())),
	}
	for route, body := range bodies {
		assert.NotContains(t, body, planted, route)
		assert.NotContains(t, body, "app.jar", route)
		assert.NotContains(t, body, "cmdline\":", route)
		assert.NotContains(t, body, "java_command", route)
	}

	var got RuntimeMetrics
	require.NoError(t, json.Unmarshal([]byte(bodies["/container/runtime-metrics"]), &got))
	require.Len(t, got.JVM, 1)
	j := got.JVM[0]
	assert.Equal(t, "17.0.9", j.JavaVersion)
	require.NotNil(t, j.FlagsExtracted.XmxBytes)
	assert.Equal(t, int64(512)<<20, *j.FlagsExtracted.XmxBytes)
	assert.Equal(t, "JAVA_TOOL_OPTIONS", j.FlagSources.XmxBytes)
	require.NotNil(t, j.FlagsExtracted.XmsBytes)
	assert.Equal(t, "cmdline", j.FlagSources.XmsBytes)
	py := findRuntime(t, got.Runtimes, runtimeNamePython)
	assert.Equal(t, "3.12.1", py.Version)
}

// hsperfdata's sun.rt.javaCommand is the main class plus program arguments.
func TestBuildJVMMetric_DoesNotServeJavaCommand(t *testing.T) {
	counters := map[string]any{
		"sun.rt.javaCommand":         "app.jar --token=" + planted,
		"java.property.java.version": "21.0.2",
	}

	m := buildJVMMetric(counters, JavaProcess{ContainerID: "c"}, containerInfo{}, "node-1")

	body, err := json.Marshal(m)
	require.NoError(t, err)
	assert.NotContains(t, string(body), planted)
	assert.Equal(t, "21.0.2", m.JavaVersion)
}
