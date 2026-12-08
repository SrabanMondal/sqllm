// Package folder compiles a database's schema, as held in the sqllm metadata
// store, into a folder of markdown that an agent navigates the way a coding
// agent navigates a repository: a small root map, one folder per area (a
// connected component of the foreign-key graph), one page per table, plus
// join, area and glossary files. Every file has a generated part and a
// "## Notes" part that people own and recompiles keep byte for byte.
package folder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/db"
)

// TableSource supplies the tables to compile. *db.SQLiteStore is one.
type TableSource interface {
	GetTables() ([]db.TableSchema, error)
}

// Options control one compile.
type Options struct {
	Database string // name shown in the root map
	Privacy  string // db.Privacy*; "" = samples
	// LLM runs the optional LLM pass with Describer for areas and tables
	// that changed since it last ran.
	LLM       bool
	Describer Describer
	// DryRun writes nothing and returns the LLM pass estimate (Result.LLM).
	DryRun bool
	Model  string // priced in the estimate
	Batch  bool   // priced at batch rates in the estimate
}

// Result summarises one compile.
type Result struct {
	Tables, Areas, MultiAreas, SingleAreas int
	Written, Unchanged                     int // markdown files
	Moved                                  int // pages moved because their table changed area
	Removed                                int // pages of dropped tables moved to _removed/
	Deleted                                int // obsolete generated files without notes
	RootTokens                             int // estimated tokens of README.md
	LLM                                    Estimate
	LLMItems                               int // names, purposes and glossary terms written by the LLM pass
}

type compiler struct {
	opt      Options
	m        *model
	old      *Manifest
	state    *Manifest
	dangling []string
}

// Compile compiles the tables of src into out.
func Compile(ctx context.Context, src TableSource, out FS, opt Options) (*Result, error) {
	privacy, err := db.ParsePrivacy(opt.Privacy)
	if err != nil {
		return nil, err
	}
	opt.Privacy = privacy
	if strings.TrimSpace(opt.Database) == "" {
		opt.Database = "database"
	}
	tables, err := src.GetTables()
	if err != nil {
		return nil, fmt.Errorf("load tables: %w", err)
	}
	old, err := loadManifest(out)
	if err != nil {
		return nil, err
	}
	c := &compiler{opt: opt, m: buildModel(tables, privacy), old: old, state: newManifest()}
	c.state.Compiler, c.state.Database, c.state.Privacy = CompilerVersion, opt.Database, privacy
	c.carryState()

	res := &Result{Tables: len(c.m.Names), Areas: len(c.m.Areas)}
	for _, a := range c.m.Areas {
		if a.single() {
			res.SingleAreas++
		} else {
			res.MultiAreas++
		}
	}

	var reqs []Request
	if opt.LLM || opt.DryRun {
		reqs = c.pendingRequests()
	}
	res.LLM = estimate(reqs, opt.Model, opt.Batch)
	if opt.DryRun {
		res.RootTokens = EstimateTokens(c.renderReadme() + "\n" + notesHeading + "\n" + defaultNotes)
		return res, nil
	}
	if opt.LLM && len(reqs) > 0 {
		if opt.Describer == nil {
			return nil, errors.New("LLM pass requested without a describer")
		}
		replies, err := opt.Describer.Describe(ctx, reqs)
		if err != nil {
			return nil, fmt.Errorf("LLM pass: %w", err)
		}
		res.LLMItems = c.applyResponses(reqs, replies)
	}

	for _, n := range c.m.Names {
		for _, fk := range c.m.Tables[n].Dangling {
			c.dangling = append(c.dangling, fmt.Sprintf("%s.%s → %s.%s", n, fk.FromColumn, fk.ToTable, fk.ToColumn))
		}
	}
	files := c.renderAll()
	if err := c.write(out, files, res); err != nil {
		return nil, err
	}
	if content, err := out.ReadFile("README.md"); err == nil {
		res.RootTokens = EstimateTokens(string(content))
	}
	return res, nil
}

// carryState keeps what the LLM pass wrote for tables and areas whose
// content has not changed.
func (c *compiler) carryState() {
	for _, n := range c.m.Names {
		ti := c.m.Tables[n]
		st := ManifestTable{Hash: ti.Hash, Path: ti.File}
		if o, ok := c.old.Tables[n]; ok && o.Hash == ti.Hash {
			st.Purpose, st.Glossary = o.Purpose, o.Glossary
		}
		c.state.Tables[n] = st
	}
	for _, a := range c.m.Areas {
		st := ManifestArea{Hash: a.Hash}
		if o, ok := c.old.Areas[a.Slug]; ok && o.Hash == a.Hash {
			st.Name, st.Summary, st.LLMDone = o.Name, o.Summary, o.LLMDone
		}
		c.state.Areas[a.Slug] = st
	}
}

// renderAll renders the generated part of every file.
func (c *compiler) renderAll() map[string]string {
	files := map[string]string{
		"README.md":    c.renderReadme(),
		"_areas.md":    c.renderAreas(),
		"_joins.md":    c.renderJoins(),
		"_glossary.md": c.renderGlossary(),
	}
	for _, a := range c.m.Areas {
		if !a.single() {
			files[a.Slug+"/_area.md"] = c.renderArea(a)
		}
	}
	for _, n := range c.m.Names {
		files[c.m.Tables[n].File] = c.renderTable(n)
	}
	return files
}

// write brings out up to date: files whose generated part changed are
// rewritten with their notes kept, pages of tables that changed area move,
// pages of dropped tables go to _removed/, and the manifest is saved. Nothing
// is written when nothing changed.
func (c *compiler) write(out FS, files map[string]string, res *Result) error {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	// Old pages of tables that still exist (claimed) and of dropped tables.
	claimed, dropped := map[string]bool{}, map[string]bool{}
	var droppedPaths []string
	for n, o := range c.old.Tables {
		if o.Path == "" {
			continue
		}
		if _, ok := c.m.Tables[n]; ok {
			claimed[o.Path] = true
		} else {
			dropped[o.Path] = true
			droppedPaths = append(droppedPaths, o.Path)
		}
	}
	sort.Strings(droppedPaths)

	// Where each file's notes come from: a table page takes them from the
	// table's previous page, wherever it was; a file never takes the notes
	// of another table's page.
	source := make(map[string]string, len(files))
	for _, p := range paths {
		if claimed[p] || dropped[p] {
			source[p] = ""
		} else {
			source[p] = p
		}
	}
	for _, n := range c.m.Names {
		if o, ok := c.old.Tables[n]; ok && o.Path != "" {
			source[c.m.Tables[n].File] = o.Path
		}
	}

	// Pages of dropped tables go to _removed/ with their notes, first, so a
	// new file at the same path cannot overwrite them.
	for _, p := range droppedPaths {
		if !out.Exists(p) {
			continue
		}
		if err := moveToRemoved(out, p, path.Base(p)); err != nil {
			return err
		}
		res.Removed++
	}

	// Read every notes section before writing anything.
	type plan struct {
		content []byte
		moved   bool
	}
	plans := map[string]plan{}
	for _, p := range paths {
		gen := files[p]
		h := shortHash(gen)
		c.state.Files[p] = h
		src := source[p]
		if src == p && c.old.Files[p] == h && out.Exists(p) {
			res.Unchanged++
			continue
		}
		notes := defaultNotes
		if src != "" {
			if data, err := out.ReadFile(src); err == nil {
				if n, ok := splitNotes(data); ok {
					notes = n
				}
			} else if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		content := []byte(gen + "\n" + notesHeading + "\n" + notes)
		moved := src != "" && src != p && out.Exists(src)
		if !moved {
			if existing, err := out.ReadFile(p); err == nil && bytes.Equal(existing, content) {
				res.Unchanged++
				continue
			}
		}
		plans[p] = plan{content: content, moved: moved}
	}

	for _, p := range paths {
		pl, ok := plans[p]
		if !ok {
			continue
		}
		if err := out.WriteFile(p, pl.content); err != nil {
			return err
		}
		res.Written++
	}
	for _, p := range paths {
		if pl, ok := plans[p]; ok && pl.moved {
			if _, stillUsed := files[source[p]]; !stillUsed {
				if err := out.Remove(source[p]); err != nil {
					return err
				}
			}
			res.Moved++
		}
	}

	// Other generated files that are no longer produced: keep them under
	// _removed/ when people wrote notes in them, else delete them.
	var obsolete []string
	for p := range c.old.Files {
		if _, ok := files[p]; !ok && !dropped[p] && !claimed[p] {
			obsolete = append(obsolete, p)
		}
	}
	sort.Strings(obsolete)
	for _, p := range obsolete {
		data, err := out.ReadFile(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if n, ok := splitNotes(data); ok && n != defaultNotes {
			if err := moveToRemoved(out, p, p); err != nil {
				return err
			}
			res.Removed++
			continue
		}
		if err := out.Remove(p); err != nil {
			return err
		}
		res.Deleted++
	}

	manifest := c.state.encode()
	if existing, err := out.ReadFile(ManifestPath); err != nil || !bytes.Equal(existing, manifest) {
		if err := out.WriteFile(ManifestPath, manifest); err != nil {
			return err
		}
	}
	return nil
}

// moveToRemoved moves a file to _removed/<name>, never overwriting.
func moveToRemoved(out FS, from, name string) error {
	data, err := out.ReadFile(from)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	ext := path.Ext(name)
	base := strings.TrimSuffix(name, ext)
	dst := "_removed/" + name
	for i := 2; out.Exists(dst); i++ {
		dst = fmt.Sprintf("_removed/%s-%d%s", base, i, ext)
	}
	if err := out.WriteFile(dst, data); err != nil {
		return err
	}
	return out.Remove(from)
}

// splitNotes returns everything after the "## Notes" heading line, byte for
// byte, and whether the heading was found.
func splitNotes(data []byte) (string, bool) {
	s := string(data)
	for i := 0; i < len(s); {
		j := strings.IndexByte(s[i:], '\n')
		line, next := s[i:], len(s)
		if j >= 0 {
			line, next = s[i:i+j], i+j+1
		}
		if strings.TrimRight(line, "\r") == notesHeading {
			return s[next:], true
		}
		i = next
	}
	return "", false
}
