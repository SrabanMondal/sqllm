package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadDotEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	content := "# comment\n\nSQLLM_T_PLAIN=abc\nSQLLM_T_QUOTED=\"x y\"\nexport SQLLM_T_EXPORT='z'\nSQLLM_T_KEEP=fromfile\nnot a pair\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SQLLM_T_KEEP", "fromenv")
	for _, k := range []string{"SQLLM_T_PLAIN", "SQLLM_T_QUOTED", "SQLLM_T_EXPORT"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}

	if err := LoadDotEnv(path); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"SQLLM_T_PLAIN":  "abc",
		"SQLLM_T_QUOTED": "x y",
		"SQLLM_T_EXPORT": "z",
		"SQLLM_T_KEEP":   "fromenv", // existing env wins
	}
	for k, v := range want {
		if got := os.Getenv(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
}

func TestLoadDotEnvMissingFile(t *testing.T) {
	if err := LoadDotEnv(filepath.Join(t.TempDir(), "nope.env")); err != nil {
		t.Fatalf("missing file should not error, got %v", err)
	}
}
