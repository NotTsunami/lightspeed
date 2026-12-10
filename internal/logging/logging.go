// Package logging sets up the zap logger both programs use through zap.S().
package logging

import (
	"fmt"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// Setup builds the logger and installs it as zap's global. format is "console"
// or "json". Caller info, stack traces and sampling are off. Sync it before
// exiting.
func Setup(format string, debug bool) (*zap.Logger, error) {
	level := zap.InfoLevel
	if debug {
		level = zap.DebugLevel
	}
	enc := zap.NewProductionEncoderConfig()
	enc.EncodeDuration = zapcore.StringDurationEncoder
	enc.EncodeLevel = zapcore.CapitalLevelEncoder
	switch format {
	case "console", "":
		format = "console"
		enc.EncodeTime = zapcore.TimeEncoderOfLayout("15:04:05")
	case "json":
		enc.EncodeTime = zapcore.ISO8601TimeEncoder
	default:
		return nil, fmt.Errorf("unknown -log-format %q (want console or json)", format)
	}
	logger, err := zap.Config{
		Level:             zap.NewAtomicLevelAt(level),
		Encoding:          format,
		EncoderConfig:     enc,
		OutputPaths:       []string{"stderr"},
		ErrorOutputPaths:  []string{"stderr"},
		DisableCaller:     true,
		DisableStacktrace: true,
	}.Build()
	if err != nil {
		return nil, fmt.Errorf("set up logging: %w", err)
	}
	zap.ReplaceGlobals(logger)
	return logger, nil
}
