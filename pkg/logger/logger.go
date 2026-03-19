// Package logger provides structured logging setup for the application.
// This file exists in pkg/logger because logging can be reused by multiple internal packages.
package logger

import (
	"log/slog"
	"os"
)

// New returns a JSON logger configured for development or production verbosity.
func New(debug bool) *slog.Logger {
	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}

	handler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})
	return slog.New(handler)
}
