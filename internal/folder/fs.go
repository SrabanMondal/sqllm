package folder

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
)

// FS is where a compiled folder lives. Paths are slash-separated and
// relative to the folder root. ReadFile returns an error matching
// fs.ErrNotExist for a missing file.
type FS interface {
	ReadFile(name string) ([]byte, error)
	WriteFile(name string, data []byte) error
	Remove(name string) error
	Exists(name string) bool
}

// DirFS is an FS rooted at a directory on disk. Writes counts files written.
type DirFS struct {
	Root   string
	Writes int
}

func (d *DirFS) full(name string) string { return filepath.Join(d.Root, filepath.FromSlash(name)) }

// ReadFile reads one file.
func (d *DirFS) ReadFile(name string) ([]byte, error) { return os.ReadFile(d.full(name)) }

// WriteFile writes one file, creating its directories.
func (d *DirFS) WriteFile(name string, data []byte) error {
	p := d.full(name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		return err
	}
	d.Writes++
	return nil
}

// Remove deletes one file, then its directory if that is left empty.
func (d *DirFS) Remove(name string) error {
	if err := os.Remove(d.full(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	dir := path.Dir(name)
	if dir != "." {
		_ = os.Remove(d.full(dir)) // fails, harmlessly, when not empty
	}
	return nil
}

// Exists reports whether a file exists.
func (d *DirFS) Exists(name string) bool {
	st, err := os.Stat(d.full(name))
	return err == nil && !st.IsDir()
}

// MemFS is an in-memory FS for tests. Writes counts files written.
type MemFS struct {
	Files  map[string][]byte
	Writes int
}

// NewMemFS returns an empty MemFS.
func NewMemFS() *MemFS { return &MemFS{Files: map[string][]byte{}} }

// ReadFile reads one file.
func (m *MemFS) ReadFile(name string) ([]byte, error) {
	b, ok := m.Files[name]
	if !ok {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrNotExist}
	}
	return append([]byte(nil), b...), nil
}

// WriteFile writes one file.
func (m *MemFS) WriteFile(name string, data []byte) error {
	m.Files[name] = append([]byte(nil), data...)
	m.Writes++
	return nil
}

// Remove deletes one file.
func (m *MemFS) Remove(name string) error {
	delete(m.Files, name)
	return nil
}

// Exists reports whether a file exists.
func (m *MemFS) Exists(name string) bool {
	_, ok := m.Files[name]
	return ok
}

// Paths lists every file, sorted.
func (m *MemFS) Paths() []string {
	out := make([]string, 0, len(m.Files))
	for p := range m.Files {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
