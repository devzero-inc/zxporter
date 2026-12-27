package main

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
)

func TestNewZapLogger_LevelFollowsLogLevel(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		want        zapcore.Level
	}{
		{"info when unset", "", zapcore.InfoLevel},
		{"debug", "debug", zapcore.DebugLevel},
		{"error", "error", zapcore.ErrorLevel},
		{"info when the value is not a level", "loud", zapcore.InfoLevel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, err := newZapLogger(tc.value)
			require.NoError(t, err)
			require.Equal(t, tc.want, logger.Level())
		})
	}
}
