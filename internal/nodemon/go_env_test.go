package nodemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidGOMEMLIMIT_AcceptsOnlyWhatTheGoRuntimeParses(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"off", true},
		{"0", true},
		{"1073741824", true},
		{"512B", true},
		{"1800KiB", true},
		{"1800MiB", true},
		{"4GiB", true},
		{"2TiB", true},
		{"9223372036854775807", true},
		{"8388607TiB", true},

		{"", false},
		{"OFF", false},
		{"1GB", false},
		{"1gib", false},
		{"1.5GiB", false},
		{"1 GiB", false},
		{" 1GiB", false},
		{"GiB", false},
		{"B", false},
		{"-1", false},
		{"+1", false},
		{"0x10", false},
		{"1_000", false},
		{"9223372036854775808", false}, // > MaxInt64
		{"8388608TiB", false},          // 2^63 bytes
		{strings.Repeat("0", maxGOMEMLIMITLen+1), false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			assert.Equal(t, tc.want, validGOMEMLIMIT(tc.value))
		})
	}
}

func TestValidGOGC_AcceptsOnlyWhatTheGoRuntimeHonours(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"off", true},
		{"100", true},
		{"0", true},
		{"-1", true},
		{"2147483647", true},

		{"", false},
		{"OFF", false},
		{"+50", false},
		{"50%", false},
		{"1e3", false},
		{"2147483648", false}, // > MaxInt32
		{"-", false},
		{strings.Repeat("1", maxGOGCLen+1), false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			assert.Equal(t, tc.want, validGOGC(tc.value))
		})
	}
}

func TestReadGoEnv(t *testing.T) {
	for _, tc := range []struct {
		name string
		// environ is the file content; nil leaves the file out.
		environ *string
		want    *GoEnv
	}{
		{
			name:    "reports both values",
			environ: ptrTo("PATH=/bin\x00GOMEMLIMIT=1800MiB\x00HOSTNAME=x\x00GOGC=off\x00"),
			want:    &GoEnv{GOMEMLIMIT: "1800MiB", GOGC: "off"},
		},
		{
			name:    "neither set is known and empty",
			environ: ptrTo("PATH=/bin\x00HOSTNAME=x\x00"),
			want:    &GoEnv{},
		},
		{
			name:    "drops values the Go runtime would not honour",
			environ: ptrTo("GOMEMLIMIT=1GB\x00GOGC=fast\x00PATH=/bin\x00"),
			want:    &GoEnv{},
		},
		{
			name:    "keeps a valid value next to an invalid one",
			environ: ptrTo("GOMEMLIMIT=2GiB\x00GOGC=50%\x00"),
			want:    &GoEnv{GOMEMLIMIT: "2GiB"},
		},
		{
			name:    "first occurrence wins, as in the Go runtime",
			environ: ptrTo("GOGC=200\x00GOGC=off\x00GOMEMLIMIT=\x00GOMEMLIMIT=1GiB\x00"),
			want:    &GoEnv{GOGC: "200"},
		},
		{
			name:    "ignores a key that only has the name as a prefix",
			environ: ptrTo("GOMEMLIMIT_EXTRA=1GiB\x00XGOGC=10\x00PATH=/bin\x00"),
			want:    &GoEnv{},
		},
		{
			name:    "unreadable environ is unknown",
			environ: nil,
			want:    nil,
		},
		{
			name:    "empty environ is unknown",
			environ: ptrTo(""),
			want:    nil,
		},
		{
			name:    "environ past the read cap is unknown",
			environ: ptrTo("GOGC=50\x00PAD=" + strings.Repeat("x", maxEnvironBytes)),
			want:    nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pidDir := t.TempDir()
			if tc.environ != nil {
				require.NoError(t, os.WriteFile(filepath.Join(pidDir, "environ"), []byte(*tc.environ), 0o644))
			}
			assert.Equal(t, tc.want, readGoEnv(pidDir))
		})
	}
}

func TestBuildRuntimeProcessMetrics_ReportsGoEnvOnlyForGoProcesses(t *testing.T) {
	const environ = "PATH=/bin\x00GOMEMLIMIT=1800MiB\x00GOGC=50\x00"
	for _, tc := range []struct {
		name        string
		kind        processKind
		runtime     string
		withEnviron bool
		want        *GoEnv
	}{
		{"go process", processKindGo, runtimeNameGo, true, &GoEnv{GOMEMLIMIT: "1800MiB", GOGC: "50"}},
		{"go process with unreadable environ", processKindGo, runtimeNameGo, false, nil},
		{"non-go process with the same environ", processKindNode, runtimeNameNodeJS, true, nil},
		{"rust process with the same environ", processKindRust, runtimeNameRust, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pidDir := t.TempDir()
			if tc.withEnviron {
				require.NoError(t, os.WriteFile(filepath.Join(pidDir, "environ"), []byte(environ), 0o644))
			}
			containerID := strings.Repeat("a", 64)
			idx := &PodContainerIndex{containerMap: map[string]containerInfo{
				containerID: {Pod: "app", Namespace: "default", Container: "app"},
			}}
			proc := RuntimeProcess{Kind: tc.kind, Runtime: tc.runtime, ContainerID: containerID, PidDir: pidDir}

			metrics, _, err := buildRuntimeProcessMetrics(
				context.Background(), []RuntimeProcess{proc}, idx, "node-1", nil, testr.New(t))
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			assert.Equal(t, tc.want, metrics[0].GoEnv)
		})
	}
}

// An entry with no GoEnv serializes exactly as it did before the field
// existed, so non-Go runtimes and unreadable environs change no payload.
func TestRuntimeProcessMetric_OmitsUnknownGoEnvFromJSON(t *testing.T) {
	for _, tc := range []struct {
		name  string
		goEnv *GoEnv
		want  string
	}{
		{"unknown", nil, ""},
		{"known, nothing set", &GoEnv{}, `"go_env":{}`},
		{"known, both set", &GoEnv{GOMEMLIMIT: "1GiB", GOGC: "off"}, `"go_env":{"GOMEMLIMIT":"1GiB","GOGC":"off"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := json.Marshal(RuntimeProcessMetric{Runtime: runtimeNameGo, GoEnv: tc.goEnv})
			require.NoError(t, err)
			if tc.want == "" {
				assert.NotContains(t, string(b), "go_env")
				return
			}
			assert.Contains(t, string(b), tc.want)
		})
	}
}

func ptrTo[T any](v T) *T { return &v }
