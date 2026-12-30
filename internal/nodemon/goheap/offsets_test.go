package goheap

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestOffsetsFor_FindsOnlyReleasesOfATabledMinor(t *testing.T) {
	layout := Offsets{MemoryLimit: 8, GCPercent: 0}
	for _, tc := range []struct {
		version string
		found   bool
	}{
		{"1.26.3", true},
		{"go1.26.3", true},
		{"1.21", true},
		{"1.21.0", true},
		{"go1.22.5 X:boringcrypto", true},
		{"go1.26.9-X:jsonv2", true},
		{"1.26.9-X:jsonv2,synctest", true},
		{"1.20.14", false},   // before the table
		{"1.99.0", false},    // a release newer than the table
		{"1.26rc1", false},   // pre-release
		{"1.26.3-rc", false}, // not a release patch number
		{"1.26rc1-X:jsonv2", false},
		{"devel go1.27-0a1b2c3 Tue Dec 1 2026", false},
		{"1.26.3 extra", false}, // a suffix that is not a GOEXPERIMENT list
		{"2.1.0", false},
		{"1.26.3.1", false},
		{"", false},
	} {
		t.Run(tc.version, func(t *testing.T) {
			got, ok := OffsetsFor(tc.version)
			assert.Equal(t, tc.found, ok)
			if tc.found {
				assert.Equal(t, layout, got)
			} else {
				assert.Zero(t, got)
			}
		})
	}
}
