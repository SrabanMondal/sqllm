package logger

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONLinesHaveFieldsAndNoColour(t *testing.T) {
	var buf bytes.Buffer
	log := newJSON(&buf, slog.LevelInfo)
	log.Debug("hidden")
	log.Info("question", "status", "ok", "ms", 7810)

	if strings.Contains(buf.String(), "\x1b") || strings.Count(buf.String(), "\n") != 1 {
		t.Fatalf("got %q", buf.String())
	}
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	if line["msg"] != "question" || line["status"] != "ok" || line["ms"] != float64(7810) || line["level"] != "INFO" || line["time"] == nil {
		t.Fatalf("got %v", line)
	}
}

func TestFileIsNotATerminal(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if isTerminal(f) {
		t.Fatal("a file was taken for a terminal")
	}
}
