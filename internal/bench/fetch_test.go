package bench

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"
)

func writeTestZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestUnzipNestedBirdLayout(t *testing.T) {
	dir := t.TempDir()
	inner := filepath.Join(dir, "inner.zip")
	writeTestZip(t, inner, map[string]string{"dev_databases/toxicology/toxicology.sqlite": "db"})
	innerBytes, err := os.ReadFile(inner)
	if err != nil {
		t.Fatal(err)
	}
	outer := filepath.Join(dir, "dev.zip")
	writeTestZip(t, outer, map[string]string{"dev_20240627/dev_databases.zip": string(innerBytes)})

	extracted, err := extractInnerZip(outer, "dev_databases.zip", dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := unzipTo(extracted, dir); err != nil {
		t.Fatal(err)
	}
	if n := countSQLite(filepath.Join(dir, "dev_databases")); n != 1 {
		t.Fatalf("found %d databases, want 1", n)
	}
}

func TestUnzipRefusesPathEscape(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.zip")
	writeTestZip(t, bad, map[string]string{"../evil.txt": "x"})
	if err := unzipTo(bad, filepath.Join(dir, "out")); err == nil {
		t.Fatal("expected an error for a path escaping the folder")
	}
}
