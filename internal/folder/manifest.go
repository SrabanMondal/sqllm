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
	Compiler string `json:"compiler"`
	Database string `json:"database"`
	Privacy  string `json:"privacy"`
	// AreasMode is how the areas were made: "fk" or "llm" (Options.Areas
	// after "auto" is resolved).
	AreasMode string `json:"areas_mode,omitempty"`
	// Grouping is the LLM grouping of the tables into areas (llm mode),
	// reused as is until --regroup.
	Grouping *Grouping                `json:"grouping,omitempty"`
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
	// LLMDone is true once the purposes pass (llm area mode) has covered this
	// table at this hash, so it is not asked again. FK mode never sets it.
	LLMDone bool `json:"llm_done,omitempty"`
}

// Grouping is what the grouping pass decided: areas by slug, and the hash of
// the table-name set it was made for.
type Grouping struct {
	TableSetHash string               `json:"table_set_hash"`
	Areas        map[string]GroupArea `json:"areas"`
}

// GroupArea is one area of a Grouping.
type GroupArea struct {
	Name    string   `json:"name"`
	Summary string   `json:"summary,omitempty"`
	Tables  []string `json:"tables"`
}

// ReadPurposes returns the table purposes the LLM pass wrote into the
// manifest of a compiled folder (empty when there is no manifest).
func ReadPurposes(out FS) (map[string]string, error) {
	m, err := loadManifest(out)
	if err != nil {
		return nil, err
	}
	p := map[string]string{}
	for n, t := range m.Tables {
		if t.Purpose != "" {
			p[n] = t.Purpose
		}
	}
	return p, nil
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
