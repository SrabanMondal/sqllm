// Package logger provides structured logging setup for the application.
// This file exists in pkg/logger because logging can be reused by multiple internal packages.
package logger

import (
	"log/slog"
	"os"

	"github.com/lmittmann/tint"
)

func New(debug bool) *slog.Logger {
	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}

	handler := tint.NewHandler(os.Stdout, &tint.Options{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	})

	return slog.New(handler)
}
