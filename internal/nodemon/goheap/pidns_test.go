package goheap

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInHostPIDNamespace_TrueOnlyWhenPid2IsTheKthreaddKernelThread(t *testing.T) {
	for _, tc := range []struct {
		name string
		stat *string // nil: no pid 2 in this namespace
		want bool
	}{
		// flags 2129984 = 0x208040: PF_KTHREAD set, as on a real host.
		{name: "host namespace", stat: ptr("2 (kthreadd) S 0 0 0 0 -1 2129984 0 0 0 0 0 0 0 0 20 0 1 0 2\n"), want: true},
		{name: "nested namespace whose pid 2 is a process", stat: ptr("2 (containerd) S 1 2 1 0 -1 4194560 0 0 0 0 0 0 0 0 20 0 9 0 50\n"), want: false},
		{name: "a process named kthreadd", stat: ptr("2 (kthreadd) S 1 2 1 0 -1 4194560 0 0 0 0 0 0 0 0 20 0 1 0 50\n"), want: false},
		{name: "truncated stat", stat: ptr("2 (kthreadd) S 0 0\n"), want: false},
		{name: "nested namespace without a pid 2", stat: nil, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.stat != nil {
				require.NoError(t, os.MkdirAll(filepath.Join(root, "2"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(root, "2", "stat"), []byte(*tc.stat), 0o644))
			}
			assert.Equal(t, tc.want, InHostPIDNamespace(root))
		})
	}
}

func ptr(s string) *string { return &s }
