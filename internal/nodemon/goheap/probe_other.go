//go:build !linux || !(amd64 || arm64)

package goheap

import "errors"

// ErrUnsupported is returned by New where the probe cannot run.
var ErrUnsupported = errors.New("go heap probe needs linux on amd64 or arm64")

// New always fails here; callers carry on without Go heap metrics.
func New() (*Tracker, error) {
	return nil, ErrUnsupported
}
