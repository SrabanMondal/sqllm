// Package logger provides structured logging setup for the application.
// This file exists in pkg/logger because logging can be reused by multiple internal packages.
package logger

import (
	"io"
	"log/slog"
	"os"

	"github.com/lmittmann/tint"
)

// New logs for a person at the command line. Colours are left out when stdout
// is not a terminal, such as a file or a pipe.
func New(debug bool) *slog.Logger {
	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}

	handler := tint.NewHandler(os.Stdout, &tint.Options{
		Level:   level,
		NoColor: !isTerminal(os.Stdout),
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	})

	return slog.New(handler)
}

// NewServer logs for a running server: like New in a terminal, else one JSON
// object per line, which log tools can search by field.
func NewServer() *slog.Logger {
	if isTerminal(os.Stdout) {
		return New(false)
	}
	return newJSON(os.Stdout, slog.LevelInfo)
}

// NewServerWarnings is NewServer for warnings and errors only, on stderr.
func NewServerWarnings() *slog.Logger {
	if isTerminal(os.Stderr) {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	}
	return newJSON(os.Stderr, slog.LevelWarn)
}

func newJSON(w io.Writer, level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level}))
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
