package nodemon

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// GoEnv is the Go runtime's memory tuning as read from a Go process's own
// /proc/<pid>/environ. The pod spec cannot show a value that a Dockerfile ENV
// or an envFrom source set, and environ holds the environment the process
// actually started with, whatever set it.
//
// A nil *GoEnv means unknown: environ could not be read (a nodemon without
// root cannot read another uid's environ). A non-nil GoEnv with an empty field
// means that variable is not set, or is set to a value the Go runtime would
// not honour (see readGoEnv).
type GoEnv struct {
	// GOMEMLIMIT is the literal value: an integer byte count with an optional
	// B, KiB, MiB, GiB or TiB suffix, or "off".
	GOMEMLIMIT string `json:"GOMEMLIMIT,omitempty"`
	// GOGC is the literal value: an integer percentage, or "off".
	GOGC string `json:"GOGC,omitempty"`
}

const (
	envGOMEMLIMIT = "GOMEMLIMIT"
	envGOGC       = "GOGC"

	// maxGOMEMLIMITLen fits the largest value Go accepts (math.MaxInt64 is 19
	// digits) plus a three-character unit suffix, with room to spare.
	maxGOMEMLIMITLen = 32
	// maxGOGCLen fits a signed 32-bit integer.
	maxGOGCLen = 11

	// maxEnvironBytes matches readEnvVars: Linux caps a process's environment
	// near 2MiB.
	maxEnvironBytes = 2 << 20
)

// readGoEnv reads GOMEMLIMIT and GOGC from pidDir/environ. It returns nil when
// environ is unreadable, empty (an exited process: a container's process always
// carries PATH and HOSTNAME) or larger than maxEnvironBytes, because then the
// absence of a variable proves nothing.
//
// environ belongs to the observed container and is attacker-controlled, so
// only values the Go runtime itself would accept are reported. That loses
// nothing: Go treats an empty or malformed GOGC as the default (100), an empty
// GOMEMLIMIT as unset, and refuses to start with a malformed GOMEMLIMIT. As in
// the Go runtime, the first occurrence of a duplicated variable wins.
func readGoEnv(pidDir string) *GoEnv {
	raw, err := readEnviron(filepath.Join(pidDir, "environ"))
	if err != nil || raw == "" {
		return nil
	}

	var (
		env               GoEnv
		seenLimit, seenGC bool
	)
	for kv := range strings.SplitSeq(raw, "\x00") {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch {
		case key == envGOMEMLIMIT && !seenLimit:
			seenLimit = true
			if validGOMEMLIMIT(value) {
				env.GOMEMLIMIT = value
			}
		case key == envGOGC && !seenGC:
			seenGC = true
			if validGOGC(value) {
				env.GOGC = value
			}
		}
		if seenLimit && seenGC {
			break
		}
	}
	return &env
}

// errEnvironTooLarge marks an environ past maxEnvironBytes: a variable beyond
// the cut would be missed, so the read cannot tell "not set" apart.
var errEnvironTooLarge = errors.New("environ exceeds read cap")

// readEnviron reads an environ file whole, unlike readFileCapped, which hides
// both read errors and truncation behind its result.
func readEnviron(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() {
		// close errors on a read-only scan are not actionable.
		_ = f.Close()
	}()

	b, err := io.ReadAll(io.LimitReader(f, maxEnvironBytes+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxEnvironBytes {
		return "", errEnvironTooLarge
	}
	return string(b), nil
}

// validGOMEMLIMIT reports whether the Go runtime accepts s as GOMEMLIMIT
// (runtime.parseByteCount, plus "off"): a non-negative integer with an optional
// B, KiB, MiB, GiB or TiB suffix whose byte count fits in an int64. Unlike the
// runtime, it rejects a leading sign ("-0"), which no one writes on purpose.
// dakr repeats this check at ingest (dakr/server/runtime_go_env.go).
func validGOMEMLIMIT(s string) bool {
	if s == "off" {
		return true
	}
	if s == "" || len(s) > maxGOMEMLIMITLen {
		return false
	}

	digits, multiplier := s, uint64(1)
	for _, unit := range []struct {
		suffix     string
		multiplier uint64
	}{
		{"KiB", 1 << 10},
		{"MiB", 1 << 20},
		{"GiB", 1 << 30},
		{"TiB", 1 << 40},
		{"B", 1},
	} {
		if trimmed, ok := strings.CutSuffix(s, unit.suffix); ok {
			digits, multiplier = trimmed, unit.multiplier
			break
		}
	}
	// ParseUint takes no sign, underscore or base prefix.
	n, err := strconv.ParseUint(digits, 10, 64)
	return err == nil && n <= uint64(1<<63-1)/multiplier
}

// validGOGC reports whether the Go runtime reads s as a GOGC setting rather
// than falling back to its default: "off" or an integer that fits in an int32
// (a negative one also turns the collector off).
func validGOGC(s string) bool {
	if s == "off" {
		return true
	}
	// ParseInt accepts a leading "+", which the Go runtime does not.
	if s == "" || len(s) > maxGOGCLen || strings.HasPrefix(s, "+") {
		return false
	}
	_, err := strconv.ParseInt(s, 10, 32)
	return err == nil
}
