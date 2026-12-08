package folder

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
)

// ManifestPath is the manifest's path inside the folder.
const ManifestPath = ".sqllm-folder.json"

// CompilerVersion is recorded in the manifest. Changing it changes no hash by
// itself; file hashes cover the rendered text.
const CompilerVersion = "folder-1"

// Manifest records what the last compile wrote, so the next one rewrites
// only what changed and keeps what the LLM pass wrote.
type Manifest struct {
	Compiler string                   `json:"compiler"`
	Database string                   `json:"database"`
	Privacy  string                   `json:"privacy"`
	Tables   map[string]ManifestTable `json:"tables"`
	Areas    map[string]ManifestArea  `json:"areas"`
	// Files maps each generated file to the hash of its generated part.
	Files map[string]string `json:"files"`
}

// ManifestTable is one table: its content hash, page path, and what the LLM
// pass wrote for it (kept while the hash is unchanged).
type ManifestTable struct {
	Hash     string            `json:"hash"`
	Path     string            `json:"path"`
	Purpose  string            `json:"llm_purpose,omitempty"`
	Glossary map[string]string `json:"llm_glossary,omitempty"`
}

// ManifestArea is one area: the hash of its tables and the LLM pass state
// (kept while the hash is unchanged).
type ManifestArea struct {
	Hash    string `json:"hash"`
	Name    string `json:"llm_name,omitempty"`
	Summary string `json:"llm_summary,omitempty"`
	// LLMDone is true once the LLM pass has covered this area at this hash,
	// even when it had nothing to say, so it is not asked again.
	LLMDone bool `json:"llm_done,omitempty"`
}

func newManifest() *Manifest {
	return &Manifest{Tables: map[string]ManifestTable{}, Areas: map[string]ManifestArea{}, Files: map[string]string{}}
}

func loadManifest(out FS) (*Manifest, error) {
	data, err := out.ReadFile(ManifestPath)
	if errors.Is(err, fs.ErrNotExist) {
		return newManifest(), nil
	}
	if err != nil {
		return nil, err
	}
	m := newManifest()
	if err := json.Unmarshal(data, m); err != nil {
		return nil, fmt.Errorf("read %s: %w", ManifestPath, err)
	}
	if m.Tables == nil {
		m.Tables = map[string]ManifestTable{}
	}
	if m.Areas == nil {
		m.Areas = map[string]ManifestArea{}
	}
	if m.Files == nil {
		m.Files = map[string]string{}
	}
	return m, nil
}

func (m *Manifest) encode() []byte {
	data, _ := json.MarshalIndent(m, "", "  ")
	return append(data, '\n')
}
