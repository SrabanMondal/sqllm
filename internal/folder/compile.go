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
	// Areas is how tables are grouped into areas: AreasFK (connected
	// components of the foreign-key graph), AreasLLM (groups chosen by the
	// LLM pass) or AreasAuto ("" too): llm when fewer than 20% of the
	// tables sit in multi-table foreign-key areas, else fk.
	Areas string
	// Regroup makes the LLM pass group the tables again (llm mode) instead
	// of reusing the saved grouping.
	Regroup bool
}

// Area modes (Options.Areas).
const (
	AreasAuto = "auto"
	AreasFK   = "fk"
	AreasLLM  = "llm"
)

// Auto mode groups areas with the LLM when fewer than autoLLMShare of the
// tables sit in multi-table foreign-key areas and the schema has at least
// autoLLMMinTables tables (a smaller schema fits on one screen as it is).
const (
	autoLLMShare     = 0.20
	autoLLMMinTables = 30
)

// ParseAreasMode checks an --areas value; "" is AreasAuto.
func ParseAreasMode(s string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", AreasAuto:
		return AreasAuto, nil
	case AreasFK:
		return AreasFK, nil
	case AreasLLM:
		return AreasLLM, nil
	}
	return "", fmt.Errorf("unknown areas mode %q (fk, llm, auto)", s)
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
	// AreasMode is the area mode used ("fk" or "llm"). In llm mode Grouped
	// says whether the areas come from an LLM grouping (else from foreign
	// keys, until the first LLM pass), GroupingStale that the saved grouping
	// was made for another set of tables, Families how many table families
	// were found, and LLMGrouping the grouping part of LLM.
	AreasMode     string
	Grouped       bool
	GroupingStale bool
	Families      int
	LLMGrouping   Estimate
}

type compiler struct {
	opt      Options
	m        *model
	old      *Manifest
	state    *Manifest
	dangling []string
	// llm area mode
	mode     string
	fams     []*family
	famOf    map[string]*family
	grouping *Grouping // nil: areas from foreign keys
}

// llmMode reports whether areas are (to be) grouped by the LLM.
func (c *compiler) llmMode() bool { return c.mode == AreasLLM }

// grouped reports whether the areas come from an LLM grouping.
func (c *compiler) grouped() bool { return c.mode == AreasLLM && c.grouping != nil }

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
	mode, err := ParseAreasMode(opt.Areas)
	if err != nil {
		return nil, err
	}
	old, err := loadManifest(out)
	if err != nil {
		return nil, err
	}
	m, fkAreas := buildGraph(tables, privacy)
	if mode == AreasAuto {
		mode = AreasFK
		if len(m.Names) >= autoLLMMinTables && multiTableShare(fkAreas, len(m.Names)) < autoLLMShare {
			mode = AreasLLM
		}
	}
	c := &compiler{opt: opt, m: m, old: old, state: newManifest(), mode: mode}
	c.state.Compiler, c.state.Database, c.state.Privacy = CompilerVersion, opt.Database, privacy
	c.state.AreasMode = mode
	c.state.Grouping = old.Grouping // kept in any mode, so switching back reuses it
	res := &Result{AreasMode: mode}
	regroup := opt.Regroup && (opt.LLM || opt.DryRun)
	if c.llmMode() {
		c.fams, c.famOf = findFamilies(m)
		res.Families = len(c.fams)
		if old.Grouping != nil && !regroup {
			c.grouping = old.Grouping
			res.GroupingStale = old.Grouping.TableSetHash != tableSetHash(m.Names)
		}
		skip := map[string]bool{}
		for _, f := range c.fams {
			for _, t := range f.Members[1:] {
				skip[t] = true
			}
		}
		findSimilar(m, skip)
		c.layout(fkAreas)
	} else {
		findSimilar(m, nil)
		layoutAreas(m, fkAreas)
		findAreaCopies(m)
	}
	c.carryTables()
	c.carryAreas()
	if c.llmMode() {
		c.shareFamilyPurposes()
	}

	var reqs []Request
	if opt.LLM || opt.DryRun {
		if c.llmMode() {
			reqs = c.purposeRequests()
		} else {
			reqs = c.pendingRequests()
		}
	}
	res.LLM = estimate(reqs, opt.Model, opt.Batch)
	needGrouping := c.llmMode() && len(m.Names) > 0 && (c.grouping == nil || regroup)
	if opt.DryRun {
		if needGrouping {
			res.LLMGrouping = estimate(c.groupingRequests(true), opt.Model, opt.Batch)
			res.LLM = res.LLM.plus(res.LLMGrouping)
		}
		res.countAreas(c.m)
		res.Grouped = c.grouped()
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
		if c.llmMode() {
			c.markPurposesDone(reqs, replies)
		}
	}
	if opt.LLM && needGrouping {
		// Pass 2 groups the tables using the purposes pass 1 just wrote: a
		// second Describe call (a second batch).
		greqs := c.groupingRequests(false)
		res.LLMGrouping = estimate(greqs, opt.Model, opt.Batch)
		res.LLM = res.LLM.plus(res.LLMGrouping)
		if opt.Describer == nil {
			return nil, errors.New("LLM pass requested without a describer")
		}
		replies, err := opt.Describer.Describe(ctx, greqs)
		if err != nil {
			return nil, fmt.Errorf("LLM grouping pass: %w", err)
		}
		if g := c.applyGrouping(greqs, replies); g != nil {
			c.grouping, c.state.Grouping = g, g
			res.GroupingStale = false
			res.LLMItems += len(g.Areas)
			c.layout(fkAreas)
			c.carryAreas()
		}
	}
	res.countAreas(c.m)
	res.Grouped = c.grouped()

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

func (r *Result) countAreas(m *model) {
	r.Tables, r.Areas, r.MultiAreas, r.SingleAreas = len(m.Names), len(m.Areas), 0, 0
	for _, a := range m.Areas {
		if a.single() {
			r.SingleAreas++
		} else {
			r.MultiAreas++
		}
	}
}

// layout (llm mode) makes the areas: from the grouping when there is one,
// else the foreign-key areas; then paths and look-alike marks.
func (c *compiler) layout(fkAreas []*area) {
	for _, ti := range c.m.Tables {
		ti.Area, ti.File = nil, ""
	}
	var areas []*area
	if c.grouping != nil {
		areas = groupedAreas(c.m, c.grouping)
	} else {
		for _, a := range fkAreas {
			a.Slug, a.CopyOf, a.CopyCount = "", nil, 0
			areas = append(areas, a)
		}
	}
	layoutAreas(c.m, areas)
	findAreaCopies(c.m)
	for n, st := range c.state.Tables {
		if ti, ok := c.m.Tables[n]; ok {
			st.Path = ti.File
			c.state.Tables[n] = st
		}
	}
}

// unassignedSlug is the area of tables the grouping did not place.
const unassignedSlug = "unassigned"

// groupedAreas builds areas from a saved grouping: tables no longer present
// are dropped, each table is placed once (first area by slug wins), and
// tables in no area go to the "unassigned" area.
func groupedAreas(m *model, g *Grouping) []*area {
	slugs := make([]string, 0, len(g.Areas))
	for s := range g.Areas {
		slugs = append(slugs, s)
	}
	sort.Strings(slugs)
	placed := map[string]bool{}
	var areas []*area
	for _, s := range slugs {
		var members []string
		for _, t := range g.Areas[s].Tables {
			if _, ok := m.Tables[t]; ok && !placed[t] {
				placed[t] = true
				members = append(members, t)
			}
		}
		if len(members) == 0 || s == unassignedSlug {
			for _, t := range members {
				placed[t] = false
			}
			continue
		}
		a := newArea(m, members)
		a.Slug = s
		areas = append(areas, a)
	}
	var rest []string
	for _, n := range m.Names {
		if !placed[n] {
			rest = append(rest, n)
		}
	}
	if len(rest) > 0 {
		a := newArea(m, rest)
		a.Slug = unassignedSlug
		areas = append(areas, a)
	}
	return areas
}

// tableSetHash hashes a sorted list of table names.
func tableSetHash(names []string) string { return shortHash(strings.Join(names, "\n")) }

// carryTables keeps what the LLM pass wrote for tables whose content has not
// changed.
func (c *compiler) carryTables() {
	for _, n := range c.m.Names {
		ti := c.m.Tables[n]
		st := ManifestTable{Hash: ti.Hash, Path: ti.File}
		if o, ok := c.old.Tables[n]; ok && o.Hash == ti.Hash {
			st.Purpose, st.Glossary, st.LLMDone = o.Purpose, o.Glossary, o.LLMDone
		}
		c.state.Tables[n] = st
	}
}

// carryAreas sets the state of every area: from the grouping for grouped
// areas, else what the LLM pass wrote for areas whose tables have not
// changed.
func (c *compiler) carryAreas() {
	c.state.Areas = map[string]ManifestArea{}
	for _, a := range c.m.Areas {
		st := ManifestArea{Hash: a.Hash}
		switch {
		case c.grouped() && a.Slug == unassignedSlug:
			st.Name = "Unassigned"
			st.Summary = "Tables the last grouping did not place (new since then, or left out); `sqllm compile --llm --regroup` places them."
		case c.grouped():
			ga := c.grouping.Areas[a.Slug]
			st.Name, st.Summary, st.LLMDone = ga.Name, ga.Summary, true
		default:
			if o, ok := c.old.Areas[a.Slug]; ok && o.Hash == a.Hash {
				st.Name, st.Summary, st.LLMDone = o.Name, o.Summary, o.LLMDone
			}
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
