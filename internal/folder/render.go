package folder

import (
	"fmt"
	"math"
	"path"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/SrabanMondal/text2sql/internal/db"
)

// GeneratedMarker opens every generated file, so people know which part
// sqllm compile rewrites.
const GeneratedMarker = `<!-- sqllm:generated. Edit only under "## Notes": sqllm compile rewrites everything above it. -->`

const notesHeading = "## Notes"

// defaultNotes is the body of a new file's "## Notes" section.
const defaultNotes = "\n<!-- Add notes here; sqllm compile keeps this section as written. -->\n"

// RootBudgetTokens is the most the root README.md may cost, in estimated
// tokens (EstimateTokens), however large the schema grows.
const RootBudgetTokens = 1500

// Rendering limits.
const (
	maxPathsPerArea   = 40
	maxExampleColumns = 5
	maxCellRunes      = 160
	maxPurposeRunes   = 240
	maxCodeValues     = 12
	maxCodeValueRunes = 16
)

// EstimateTokens estimates the model tokens of a text as ceil(runes / 3),
// the estimate sqllm uses for schema context.
func EstimateTokens(s string) int { return (utf8.RuneCountInString(s) + 2) / 3 }

// purposeOf returns a table's one-line purpose and whether the LLM pass
// wrote it. A stored description wins over an LLM one.
func (c *compiler) purposeOf(name string) (string, bool) {
	ti := c.m.Tables[name]
	if d := storedDescription(ti.T); d != "" {
		return d, false
	}
	if p := c.state.Tables[name].Purpose; p != "" {
		return p, true
	}
	return "", false
}

// storedDescription is the table's stored intent, unless it is sqllm's
// placeholder ("Table x with 5 columns", also with ", covering: …" column
// snippets after it, as bench stores write), which is no description.
func storedDescription(t db.TableSchema) string {
	d := oneLine(t.Intent)
	if d == "" || strings.HasPrefix(d, oneLine(fmt.Sprintf("Table %s with %d columns", t.TableName, len(t.Columns)))) {
		return ""
	}
	return d
}

func (c *compiler) areaTitle(a *area) (string, string) {
	st := c.state.Areas[a.Slug]
	return st.Name, st.Summary
}

// deterministicSummary lists an area's tables, the central one first.
func (c *compiler) deterministicSummary(a *area, max int) string {
	names := []string{a.Central + " (hub)"}
	for _, t := range a.Tables {
		if t != a.Central {
			names = append(names, t)
		}
	}
	return joinWithinLimit(names, max)
}

func (c *compiler) renderReadme() string {
	var b strings.Builder
	b.WriteString(GeneratedMarker + "\n")
	fmt.Fprintf(&b, "# %s\n\n", oneLine(c.opt.Database))
	multi, single := 0, 0
	for _, a := range c.m.Areas {
		if a.single() {
			single++
		} else {
			multi++
		}
	}
	how := "An area is a set of tables linked by foreign keys; each area is a folder."
	switch {
	case c.grouped():
		how = "This schema has few foreign keys, so an area is a group of related tables chosen by the LLM pass; each area is a folder."
	case c.llmMode():
		how = "This schema has few foreign keys and its areas are not grouped yet (the LLM pass, `sqllm compile --llm`, groups them); " +
			"until then an area is a set of tables linked by foreign keys; each area is a folder."
	}
	fmt.Fprintf(&b, "%s in %s (%d multi-table, %d single-table). %s\n\n",
		plural(len(c.m.Names), "table"), plural(len(c.m.Areas), "area"), multi, single, how)
	b.WriteString("Files: `_areas.md` (every area and its tables), `_joins.md` (foreign keys and join paths), `_glossary.md` (codes and terms). ")
	b.WriteString("A multi-table area has `<area>/_area.md`; every table has `<area>/<table>.md`.\n\n")
	b.WriteString("## Areas\n\n")

	footer := "\n" + notesHeading + "\n" + defaultNotes
	budget := RootBudgetTokens*3 - utf8.RuneCountInString(b.String()) - utf8.RuneCountInString(footer) - 120 // room for the "+N more" lines
	singleHead := fmt.Sprintf("- %d single-table areas (one table each, page at `<area>/<table>.md`): ", single)
	if single > 0 {
		// The single-table line is written even when the area lines fill
		// the budget, so its fixed part is reserved up front.
		budget -= utf8.RuneCountInString(singleHead)
	}

	var lines []string
	used := 0
	shownMulti := 0
	for _, a := range c.m.Areas {
		if a.single() {
			continue
		}
		name, summary := c.areaTitle(a)
		if c.grouped() {
			// LLM areas: a shorter line, and the description shares the
			// budget evenly so every area fits on the map.
			line := fmt.Sprintf("- %s/ (%d tables): ", a.Slug, len(a.Tables))
			room := budget/max(multi, 1) - utf8.RuneCountInString(line) - 1
			desc := name
			if summary != "" {
				desc += ": " + summary
			}
			if l := a.copyLabel(); l != "" {
				desc = l + ". " + desc
			}
			line += clipRunes(desc, min(max(room, 24), 110)) + "\n"
			n := utf8.RuneCountInString(line)
			if used+n > budget {
				break
			}
			used += n
			lines = append(lines, line)
			shownMulti++
			continue
		}
		desc := c.deterministicSummary(a, 90)
		if name != "" {
			desc = name
			if summary != "" {
				desc += ": " + summary
			}
			desc = clipRunes(desc, 110)
		}
		if l := a.copyLabel(); l != "" {
			desc = l + ". " + desc
		}
		line := fmt.Sprintf("- [%s/](%s/_area.md) %d tables: %s\n", a.Slug, a.Slug, len(a.Tables), desc)
		n := utf8.RuneCountInString(line)
		if used+n > budget {
			break
		}
		used += n
		lines = append(lines, line)
		shownMulti++
	}
	for _, l := range lines {
		b.WriteString(l)
	}
	if shownMulti < multi {
		fmt.Fprintf(&b, "- +%d more multi-table areas, see `_areas.md`\n", multi-shownMulti)
	}
	if single > 0 {
		head := singleHead
		room := budget - used
		var names []string
		shown, n := 0, 0
		for _, a := range c.m.Areas {
			if !a.single() {
				continue
			}
			item := "`" + a.Slug + "`"
			add := utf8.RuneCountInString(item) + 2
			if n+add > room {
				break
			}
			names = append(names, item)
			n += add
			shown++
		}
		b.WriteString(head + strings.Join(names, ", "))
		if shown < single {
			if shown > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "+%d more, see `_areas.md`", single-shown)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func (c *compiler) renderAreas() string {
	var b strings.Builder
	b.WriteString(GeneratedMarker + "\n# Areas\n\n")
	b.WriteString("Every area with its tables, larger areas first.\n\n## Multi-table areas\n\n")
	found := false
	for _, a := range c.m.Areas {
		if a.single() {
			continue
		}
		found = true
		name, _ := c.areaTitle(a)
		title := ""
		if name != "" {
			title = " " + name
		}
		if l := a.copyLabel(); l != "" {
			title += " — " + l
		}
		links := make([]string, 0, len(a.Tables))
		for _, t := range a.Tables {
			links = append(links, fmt.Sprintf("[%s](%s)", mdText(t), c.m.Tables[t].File))
		}
		fmt.Fprintf(&b, "- [%s/](%s/_area.md)%s (%d tables): %s\n", a.Slug, a.Slug, title, len(a.Tables), strings.Join(links, ", "))
	}
	if !found {
		b.WriteString("None.\n")
	}
	b.WriteString("\n## Single-table areas\n\n")
	found = false
	for _, a := range c.m.Areas {
		if !a.single() {
			continue
		}
		found = true
		t := a.Tables[0]
		line := fmt.Sprintf("- [%s](%s)", mdText(t), c.m.Tables[t].File)
		if p, _ := c.purposeOf(t); p != "" {
			line += ": " + clipRunes(p, 100)
		}
		b.WriteString(line + "\n")
	}
	if !found {
		b.WriteString("None.\n")
	}
	return b.String()
}

func (c *compiler) renderJoins() string {
	var b strings.Builder
	b.WriteString(GeneratedMarker + "\n# Joins\n\n")
	b.WriteString("Foreign-key edges (`a.col = b.col`) by area, then the shortest join path between tables of an area that are not linked directly.\n")
	found := false
	for _, a := range c.m.Areas {
		if len(a.Edges) == 0 {
			continue
		}
		found = true
		fmt.Fprintf(&b, "\n## %s\n\nEdges:\n", a.Slug)
		for _, e := range a.Edges {
			fmt.Fprintf(&b, "- %s\n", e)
		}
		paths, total := areaPaths(a, maxPathsPerArea)
		if len(paths) > 0 {
			b.WriteString("\nPaths:\n")
			for _, p := range paths {
				b.WriteString("- " + p + "\n")
			}
			if total > len(paths) {
				fmt.Fprintf(&b, "- +%d more pairs; follow the edges above\n", total-len(paths))
			}
		}
	}
	if c.grouped() {
		// LLM areas need not follow foreign keys: list the ones that cross.
		var cross []string
		for _, n := range c.m.Names {
			for _, e := range c.m.Tables[n].Out {
				if c.m.Tables[e.To].Area != c.m.Tables[n].Area {
					cross = append(cross, fmt.Sprintf("- %s (%s/ → %s/)", e, c.m.Tables[n].Area.Slug, c.m.Tables[e.To].Area.Slug))
				}
			}
		}
		if len(cross) > 0 {
			found = true
			b.WriteString("\n## Between areas\n\n" + strings.Join(cross, "\n") + "\n")
		}
	}
	if !found {
		b.WriteString("\nNo foreign keys in this schema.\n")
	}
	if len(c.dangling) > 0 {
		b.WriteString("\n## Foreign keys to tables outside the schema\n\n")
		for _, d := range c.dangling {
			b.WriteString("- " + d + "\n")
		}
	}
	return b.String()
}

// areaPaths returns the shortest join path (BFS over the undirected
// foreign-key graph) for each pair of tables of the area that are two or
// more steps apart, at most max of them, and how many such pairs exist.
func areaPaths(a *area, max int) ([]string, int) {
	adj := map[string][]string{}
	link := map[[2]string]edge{}
	for _, e := range a.Edges {
		if e.From == e.To {
			continue
		}
		for _, k := range [][2]string{{e.From, e.To}, {e.To, e.From}} {
			if _, ok := link[k]; !ok {
				link[k] = e
				adj[k[0]] = append(adj[k[0]], k[1])
			}
		}
	}
	for k := range adj {
		sort.Strings(adj[k])
	}
	var out []string
	total := 0
	for i, src := range a.Tables {
		prev := map[string]string{src: ""}
		queue := []string{src}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, nb := range adj[cur] {
				if _, ok := prev[nb]; !ok {
					prev[nb] = cur
					queue = append(queue, nb)
				}
			}
		}
		for _, dst := range a.Tables[i+1:] {
			if _, ok := prev[dst]; !ok {
				continue
			}
			var hops []string
			for at := dst; at != src; at = prev[at] {
				hops = append([]string{at}, hops...)
			}
			if len(hops) < 2 {
				continue // linked directly: listed under Edges
			}
			total++
			if len(out) >= max {
				continue
			}
			steps := make([]string, 0, len(hops))
			from := src
			for _, h := range hops {
				steps = append(steps, link[[2]string{from, h}].String())
				from = h
			}
			out = append(out, fmt.Sprintf("%s → %s: %s", src, dst, strings.Join(steps, ", ")))
		}
	}
	return out, total
}

func (c *compiler) renderGlossary() string {
	var b strings.Builder
	b.WriteString(GeneratedMarker + "\n# Glossary\n\n")
	b.WriteString("## Codes\n\nCode-like columns (few distinct short text values, from column profiles), by area.")
	if !showsValues(c.opt.Privacy) {
		fmt.Fprintf(&b, " Privacy mode %q shows no values.", c.opt.Privacy)
	}
	b.WriteString("\n")
	anyCodes := false
	for _, a := range c.m.Areas {
		var lines []string
		for _, t := range a.Tables {
			for _, col := range c.m.Tables[t].T.Columns {
				vals, distinct, ok := codeValues(col)
				if !ok {
					continue
				}
				if len(vals) > 0 {
					lines = append(lines, fmt.Sprintf("- %s.%s: %s", t, col.Name, strings.Join(vals, ", ")))
				} else {
					lines = append(lines, fmt.Sprintf("- %s.%s: %d distinct values", t, col.Name, distinct))
				}
			}
		}
		if len(lines) == 0 {
			continue
		}
		anyCodes = true
		fmt.Fprintf(&b, "\n### %s\n\n%s\n", a.Slug, strings.Join(lines, "\n"))
	}
	if !anyCodes {
		b.WriteString("\nNo code-like columns found.\n")
	}

	var meaning strings.Builder
	for _, a := range c.m.Areas {
		var lines []string
		for _, t := range a.Tables {
			g := c.state.Tables[t].Glossary
			terms := make([]string, 0, len(g))
			for k := range g {
				terms = append(terms, k)
			}
			sort.Strings(terms)
			for _, k := range terms {
				lines = append(lines, fmt.Sprintf("- %s: %s (%s)", oneLine(k), oneLine(g[k]), t))
			}
		}
		if len(lines) > 0 {
			fmt.Fprintf(&meaning, "\n### %s\n\n%s\n", a.Slug, strings.Join(lines, "\n"))
		}
	}
	if meaning.Len() > 0 {
		b.WriteString("\n## Meanings\n\nAbbreviations and codes, written by the LLM pass; check before relying on them.\n")
		b.WriteString(meaning.String())
	}
	return b.String()
}

// codeValues reports whether a column looks like a code (text, few short
// distinct values) and returns its values as SQL literals when the privacy
// mode shows them.
func codeValues(col db.ColumnData) ([]string, int64, bool) {
	p := col.Profile
	if p == nil || p.Masked || p.DistinctCapped || p.DistinctCount < 2 || p.DistinctCount > maxCodeValues || col.PrimaryKey || isNumericType(col.Type) {
		return nil, 0, false
	}
	var vals []string
	for _, v := range p.TopValues {
		if utf8.RuneCountInString(v.Value) > maxCodeValueRunes {
			return nil, 0, false
		}
		vals = append(vals, sqlLiteral(v.Value))
	}
	return vals, p.DistinctCount, true
}

func (c *compiler) renderArea(a *area) string {
	var b strings.Builder
	b.WriteString(GeneratedMarker + "\n")
	name, summary := c.areaTitle(a)
	if name != "" {
		fmt.Fprintf(&b, "# Area %s: %s\n\n", a.Slug, name)
	} else {
		fmt.Fprintf(&b, "# Area %s\n\n", a.Slug)
	}
	if summary != "" {
		b.WriteString(summary + " (written by the LLM pass)\n\n")
	}
	if l := a.copyLabel(); l != "" {
		fmt.Fprintf(&b, "**%s.** Original area: [%s/](../%s/_area.md).\n\n", l, a.CopyOf.Slug, a.CopyOf.Slug)
	}
	if c.grouped() {
		return c.renderGroupedArea(&b, a)
	}
	fmt.Fprintf(&b, "%d tables linked by %d foreign keys. ", len(a.Tables), len(a.Edges))
	keys := append([]string(nil), a.Tables...)
	sort.SliceStable(keys, func(i, j int) bool { return c.m.Tables[keys[i]].Degree > c.m.Tables[keys[j]].Degree })
	var key []string
	for _, k := range keys {
		if len(key) == 3 || c.m.Tables[k].Degree == 0 {
			break
		}
		d := c.m.Tables[k].Degree
		unit := "links"
		if d == 1 {
			unit = "link"
		}
		key = append(key, fmt.Sprintf("%s (%d %s)", k, d, unit))
	}
	b.WriteString("Key tables: " + strings.Join(key, ", ") + ".\n\n## Tables\n\n")
	for _, t := range a.Tables {
		line := fmt.Sprintf("- [%s](%s)", mdText(t), path.Base(c.m.Tables[t].File))
		if p, _ := c.purposeOf(t); p != "" {
			line += ": " + clipRunes(p, 120)
		}
		b.WriteString(line + "\n")
	}
	b.WriteString("\n## Joins\n\n")
	for _, e := range a.Edges {
		b.WriteString("- " + e.String() + "\n")
	}
	fmt.Fprintf(&b, "\nJoin paths between tables that are not linked directly: `_joins.md`, section %s.\n", a.Slug)
	return b.String()
}

// keyTables lists up to three members with foreign-key links, most first.
func (c *compiler) keyTables(a *area) []string {
	keys := append([]string(nil), a.Tables...)
	sort.SliceStable(keys, func(i, j int) bool { return c.m.Tables[keys[i]].Degree > c.m.Tables[keys[j]].Degree })
	var key []string
	for _, k := range keys {
		if len(key) == 3 || c.m.Tables[k].Degree == 0 {
			break
		}
		d := c.m.Tables[k].Degree
		unit := "links"
		if d == 1 {
			unit = "link"
		}
		key = append(key, fmt.Sprintf("%s (%d %s)", k, d, unit))
	}
	return key
}

// renderGroupedArea is the rest of an area page for an LLM-grouped area: a
// family is listed once, with links to its first and last tables.
func (c *compiler) renderGroupedArea(b *strings.Builder, a *area) string {
	fmt.Fprintf(b, "%d tables grouped by the LLM pass; %d foreign keys inside.", len(a.Tables), len(a.Edges))
	if key := c.keyTables(a); len(key) > 0 {
		b.WriteString(" Key tables: " + strings.Join(key, ", ") + ".")
	}
	b.WriteString("\n\n## Tables\n\n")
	done := map[*family]bool{}
	for _, t := range a.Tables {
		f := c.famOf[t]
		if f != nil && done[f] {
			continue
		}
		var line string
		if f != nil {
			done[f] = true
			in := 0
			for _, m := range f.Members {
				if c.m.Tables[m].Area == a {
					in++
				}
			}
			first, last := f.Members[0], f.Members[len(f.Members)-1]
			line = fmt.Sprintf("- %s: family of %d tables with the same columns, [%s](%s) … [%s](%s)", mdText(f.Pattern), in,
				mdText(first), path.Base(c.m.Tables[first].File), mdText(last), path.Base(c.m.Tables[last].File))
			if c.m.Tables[first].Area != a || c.m.Tables[last].Area != a {
				line = fmt.Sprintf("- %s: family of %d tables with the same columns (%d here), first [%s](%s)", mdText(f.Pattern), len(f.Members), in,
					mdText(t), path.Base(c.m.Tables[t].File))
			}
		} else {
			line = fmt.Sprintf("- [%s](%s)", mdText(t), path.Base(c.m.Tables[t].File))
		}
		if p, _ := c.purposeOf(t); p != "" {
			line += ": " + clipRunes(p, 120)
		}
		b.WriteString(line + "\n")
	}
	if len(a.Edges) > 0 {
		b.WriteString("\n## Joins\n\n")
		for _, e := range a.Edges {
			b.WriteString("- " + e.String() + "\n")
		}
		fmt.Fprintf(b, "\nJoin paths between tables that are not linked directly: `_joins.md`, section %s.\n", a.Slug)
	}
	return b.String()
}

func (c *compiler) renderTable(name string) string {
	ti := c.m.Tables[name]
	t := ti.T
	var b strings.Builder
	b.WriteString(GeneratedMarker + "\n")
	fmt.Fprintf(&b, "# %s\n\n", oneLine(name))
	if ti.Area.single() {
		b.WriteString("Area: own area (no foreign keys to other tables)")
	} else {
		fmt.Fprintf(&b, "Area: [%s](_area.md)", ti.Area.Slug)
	}
	if rows, ok := tableRows(t); ok {
		fmt.Fprintf(&b, " · %s rows", formatCount(rows))
	}
	fmt.Fprintf(&b, " · %d columns\n\n", len(t.Columns))
	if p, byLLM := c.purposeOf(name); p != "" {
		b.WriteString("Purpose: " + clipRunes(p, maxPurposeRunes))
		if byLLM {
			b.WriteString(" (written by the LLM pass)")
		}
		b.WriteString("\n")
	} else {
		b.WriteString("Purpose: no description stored.\n")
	}
	if f := c.famOf[name]; f != nil {
		fmt.Fprintf(&b, "Family: one of %d tables %s with the same columns (first %s, last %s).\n",
			len(f.Members), oneLine(f.Pattern), oneLine(f.Members[0]), oneLine(f.Members[len(f.Members)-1]))
	}

	b.WriteString("\n## Columns\n\n| Column | Type | Null | Key | Description | Data |\n|---|---|---|---|---|---|\n")
	for _, col := range t.Columns {
		var keys []string
		if col.PrimaryKey {
			keys = append(keys, "PK")
		}
		for _, e := range ti.Out {
			if e.FromCol == col.Name {
				keys = append(keys, "FK → "+e.To+"."+e.ToCol)
			}
		}
		null := "yes"
		if col.NotNull {
			null = "no"
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n",
			mdCell(col.Name), mdCell(col.Type), null, mdCell(strings.Join(keys, ", ")),
			mdCell(clipRunes(oneLine(col.SemanticHint), maxCellRunes)), mdCell(profileSummary(col)))
	}

	if len(ti.Out)+len(ti.In)+len(ti.Dangling) > 0 {
		b.WriteString("\n## Foreign keys\n\n")
		for _, e := range ti.Out {
			fmt.Fprintf(&b, "- out: %s.%s → [%s](%s).%s\n", name, e.FromCol, mdText(e.To), relLink(ti.File, c.m.Tables[e.To].File), e.ToCol)
		}
		for _, fk := range ti.Dangling {
			fmt.Fprintf(&b, "- out: %s.%s → %s.%s (table not in the schema)\n", name, fk.FromColumn, fk.ToTable, fk.ToColumn)
		}
		for _, e := range ti.In {
			if e.From == name {
				continue // self reference, listed as out
			}
			fmt.Fprintf(&b, "- in: [%s](%s).%s → %s.%s\n", mdText(e.From), relLink(ti.File, c.m.Tables[e.From].File), e.FromCol, name, e.ToCol)
		}
	}

	if len(ti.Similar) > 0 {
		b.WriteString("\n## Similar tables\n\n")
		for i, s := range ti.Similar {
			if i == maxSimilarPerPage {
				fmt.Fprintf(&b, "- +%d more similar tables\n", len(ti.Similar)-i)
				break
			}
			fmt.Fprintf(&b, "- %s ([page](%s))\n", s.text(name), relLink(ti.File, c.m.Tables[s.Other].File))
		}
	}

	b.WriteString("\n## Example\n\n```sql\n" + exampleQuery(t) + "\n```\n")
	return b.String()
}

// exampleQuery selects a few columns (keys first) from the table.
func exampleQuery(t db.TableSchema) string {
	var cols []string
	for _, c := range t.Columns {
		if c.PrimaryKey && len(cols) < maxExampleColumns {
			cols = append(cols, quoteIdent(c.Name))
		}
	}
	for _, c := range t.Columns {
		if !c.PrimaryKey && len(cols) < maxExampleColumns {
			cols = append(cols, quoteIdent(c.Name))
		}
	}
	if len(cols) == 0 {
		cols = []string{"*"}
	}
	return fmt.Sprintf("SELECT %s FROM %s LIMIT 5;", strings.Join(cols, ", "), quoteIdent(t.TableName))
}

func quoteIdent(s string) string {
	simple := s != ""
	for i, r := range s {
		if !(r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (i > 0 && r >= '0' && r <= '9')) {
			simple = false
			break
		}
	}
	if simple && !sqlKeywords[strings.ToUpper(s)] {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

var sqlKeywords = map[string]bool{
	"SELECT": true, "FROM": true, "WHERE": true, "GROUP": true, "ORDER": true, "BY": true, "LIMIT": true,
	"TABLE": true, "INDEX": true, "KEY": true, "VALUES": true, "JOIN": true, "ON": true, "AS": true,
	"AND": true, "OR": true, "NOT": true, "NULL": true, "IN": true, "IS": true, "CASE": true, "WHEN": true,
	"END": true, "DEFAULT": true, "CHECK": true, "UNIQUE": true, "PRIMARY": true, "FOREIGN": true,
	"REFERENCES": true, "USER": true, "ROW": true, "SET": true, "UPDATE": true, "DELETE": true, "INSERT": true,
}

// profileSummary is a short, privacy-safe description of a column's data.
func profileSummary(col db.ColumnData) string {
	p := col.Profile
	if p == nil || p.Privacy == db.PrivacySchema {
		return ""
	}
	if p.SampledRows <= 0 {
		if p.TableRows == 0 {
			return "empty table"
		}
		return ""
	}
	var parts []string
	numeric := isNumericType(col.Type)
	switch {
	case p.Masked:
		parts = append(parts, "personal data, values hidden")
	case len(p.TopValues) > 0 && !p.DistinctCapped && p.DistinctCount <= 10:
		vals := make([]string, 0, 6)
		for i, v := range p.TopValues {
			if i == 6 {
				vals = append(vals, "…")
				break
			}
			vals = append(vals, valueLiteral(v.Value, numeric))
		}
		parts = append(parts, distinctLabel(p)+": "+strings.Join(vals, ", "))
	default:
		if p.Min != "" || p.Max != "" {
			parts = append(parts, "range "+clipRunes(oneLine(p.Min), 30)+" .. "+clipRunes(oneLine(p.Max), 30))
		}
		label := distinctLabel(p)
		var ex []string
		for _, v := range p.TopValues {
			if len(ex) == 3 {
				break
			}
			if v.Value != "" {
				ex = append(ex, valueLiteral(v.Value, numeric))
			}
		}
		if len(ex) > 0 {
			label += "; e.g. " + strings.Join(ex, ", ")
		}
		if p.DistinctCount > 0 {
			parts = append(parts, label)
		}
	}
	if p.NullFraction >= 0.005 {
		parts = append(parts, formatShare(p.NullFraction)+" null")
	}
	return clipRunes(strings.Join(parts, "; "), maxCellRunes)
}

func distinctLabel(p *db.ColumnProfile) string {
	if p.DistinctCapped {
		return formatCount(p.DistinctCount) + "+ distinct"
	}
	return formatCount(p.DistinctCount) + " distinct"
}

func valueLiteral(v string, numeric bool) string {
	if numeric {
		if _, err := strconv.ParseFloat(v, 64); err == nil {
			return v
		}
	}
	return sqlLiteral(clipRunes(oneLine(v), 30))
}

func sqlLiteral(v string) string { return "'" + strings.ReplaceAll(v, "'", "''") + "'" }

func tableRows(t db.TableSchema) (int64, bool) {
	for _, c := range t.Columns {
		if c.Profile != nil && c.Profile.TableRows >= 0 && c.Profile.Privacy != db.PrivacySchema {
			return c.Profile.TableRows, true
		}
	}
	return 0, false
}

func showsValues(mode string) bool { return db.ShowsValues(mode) }

func isNumericType(typ string) bool {
	t := strings.ToUpper(typ)
	for _, k := range []string{"INT", "REAL", "FLOA", "DOUB", "NUMERIC", "DECIMAL"} {
		if strings.Contains(t, k) {
			return true
		}
	}
	return false
}

// relLink is the relative link from one folder file to another.
func relLink(from, to string) string {
	fd, td := path.Dir(from), path.Dir(to)
	if fd == td {
		return path.Base(to)
	}
	if fd == "." {
		return to
	}
	return "../" + to
}

func mdCell(s string) string {
	s = oneLine(s)
	s = strings.ReplaceAll(s, `\`, `\\`)
	return strings.ReplaceAll(s, "|", `\|`)
}

// mdText escapes the characters that would break a link label.
func mdText(s string) string {
	r := strings.NewReplacer("[", `\[`, "]", `\]`)
	return r.Replace(oneLine(s))
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func clipRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max-1]) + "…"
}

func joinWithinLimit(items []string, max int) string {
	var b strings.Builder
	for i, it := range items {
		sep := ""
		if i > 0 {
			sep = ", "
		}
		if utf8.RuneCountInString(b.String())+len(sep)+utf8.RuneCountInString(it) > max {
			if i == 0 {
				return clipRunes(it, max)
			}
			fmt.Fprintf(&b, ", +%d more", len(items)-i)
			break
		}
		b.WriteString(sep + it)
	}
	return b.String()
}

func formatShare(f float64) string {
	pct := f * 100
	if pct < 1 {
		return "<1%"
	}
	return strconv.Itoa(int(math.Round(pct))) + "%"
}

func formatCount(n int64) string {
	s := strconv.FormatInt(n, 10)
	if n < 10000 {
		return s
	}
	var b strings.Builder
	pre := len(s) % 3
	if pre > 0 {
		b.WriteString(s[:pre])
	}
	for i := pre; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}
