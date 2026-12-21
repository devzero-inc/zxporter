package goheap

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInHostPIDNamespace_TrueOnlyWhenPid2IsKthreadd(t *testing.T) {
	for _, tc := range []struct {
		name string
		comm *string // nil: no pid 2 in this namespace
		want bool
	}{
		{name: "host namespace", comm: ptr("kthreadd\n"), want: true},
		{name: "nested namespace whose pid 2 is a process", comm: ptr("containerd\n"), want: false},
		{name: "nested namespace without a pid 2", comm: nil, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.comm != nil {
				require.NoError(t, os.MkdirAll(filepath.Join(root, "2"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(root, "2", "comm"), []byte(*tc.comm), 0o644))
			}
			assert.Equal(t, tc.want, InHostPIDNamespace(root))
		})
	}
}

func ptr(s string) *string { return &s }
