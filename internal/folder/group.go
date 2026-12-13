package folder

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// LLM pass of the llm area mode: pass 1 writes table purposes (one table per
// family), pass 2 groups the tables into areas.
const (
	// maxPurposePromptTokens caps a pass-1 prompt; tables are packed by size.
	maxPurposePromptTokens = 6000
	// maxBriefColumns and maxBriefDescRunes cap what pass 1 shows of a table.
	maxBriefColumns   = 40
	maxBriefDescRunes = 80
	// maxGroupEntries is the most lines one grouping request lists. Databases
	// seen so far have at most ~800 entries after families, so this is one
	// request each. A longer list is cut into chunks of this size, each
	// grouped on its own (areas are not merged across chunks). The chunk is
	// 1,000, not more, because the reply repeats every entry name (~12 output
	// tokens each) and replies are capped at 16k output tokens.
	maxGroupEntries = 1000
	// groupEstimatePurpose stands in, in a dry run, for a purpose pass 1 has
	// not written yet: ~25 tokens.
	groupEstimatePurposeRunes = 75
)

// capBrief is the pass-1 brief of a table: at most maxBriefColumns columns,
// descriptions clipped to maxBriefDescRunes.
func (c *compiler) capBrief(name string) TableBrief {
	tb := c.brief(name)
	if len(tb.Columns) > maxBriefColumns {
		tb.MoreColumns = len(tb.Columns) - maxBriefColumns
		tb.Columns = tb.Columns[:maxBriefColumns]
	}
	for i := range tb.Columns {
		tb.Columns[i].Description = clipRunes(oneLine(tb.Columns[i].Description), maxBriefDescRunes)
	}
	return tb
}

// purposeRequests lists the pass-1 requests: tables (one per family) that
// need a purpose or glossary and that the pass has not covered at their
// current hash, packed so each prompt stays under maxPurposePromptTokens.
func (c *compiler) purposeRequests() []Request {
	var briefs []TableBrief
	seen := map[*family]bool{}
	for _, n := range c.m.Names {
		f := c.famOf[n]
		if f == nil {
			if !c.state.Tables[n].LLMDone && c.needsLLM(n) {
				briefs = append(briefs, c.capBrief(n))
			}
			continue
		}
		if seen[f] {
			continue
		}
		seen[f] = true
		need, noDesc := false, false
		for _, t := range f.Members {
			if !c.state.Tables[t].LLMDone && c.needsLLM(t) {
				need = true
			}
			if storedDescription(c.m.Tables[t].T) == "" {
				noDesc = true
			}
		}
		if !need {
			continue
		}
		tb := c.capBrief(f.rep())
		tb.NeedPurpose = tb.NeedPurpose || noDesc
		tb.Family, tb.FamilySize = f.Pattern, len(f.Members)
		briefs = append(briefs, tb)
	}

	head := purposeHeader()
	headRunes := utf8.RuneCountInString(head)
	var reqs []Request
	var cur []TableBrief
	var body strings.Builder
	flush := func() {
		if len(cur) == 0 {
			return
		}
		reqs = append(reqs, Request{ID: "purposes-" + strconv.Itoa(len(reqs)+1), Kind: KindPurposes, Tables: cur, Prompt: head + body.String()})
		cur = nil
		body.Reset()
	}
	for _, tb := range briefs {
		sec := purposeSection(tb)
		runes := headRunes + utf8.RuneCountInString(body.String()) + utf8.RuneCountInString(sec)
		if len(cur) > 0 && (runes+2)/3 > maxPurposePromptTokens {
			flush()
		}
		cur = append(cur, tb)
		body.WriteString(sec)
	}
	flush()
	return reqs
}

func purposeHeader() string {
	var b strings.Builder
	b.WriteString("These tables belong to one database that has few or no foreign keys. ")
	b.WriteString("A table marked as a family stands for several tables with the same columns that differ only by a date or number suffix.\n")
	b.WriteString("Return JSON in this shape:\n")
	b.WriteString(`{"purposes": {"<table>": "..."}, "glossary": {"<table>": {"<term>": "<meaning>"}}}` + "\n")
	b.WriteString("- purposes: one sentence (under 20 words) for each table marked NEEDS PURPOSE, and no others: what one row is and what the table is about. " +
		"For a family, describe the whole family (leave out the date or number).\n")
	b.WriteString("- glossary: meanings of abbreviations in table or column names and of the listed code values, at most 8 per table, " +
		"only when you are confident; leave out what you would guess. Use the exact code value or abbreviation as the term.\n\nTables:\n")
	return b.String()
}

func purposeSection(t TableBrief) string {
	var b strings.Builder
	b.WriteString("\n### " + t.Name)
	if t.NeedPurpose {
		b.WriteString(" (NEEDS PURPOSE)")
	}
	b.WriteString("\n")
	if t.Family != "" {
		fmt.Fprintf(&b, "Family: one of %d tables %s with the same columns.\n", t.FamilySize, t.Family)
	}
	if t.Description != "" {
		b.WriteString("Description: " + clipRunes(t.Description, 300) + "\n")
	}
	for _, c := range t.Columns {
		line := "- " + c.Name + " " + c.Type
		if c.Description != "" {
			line += ": " + c.Description
		}
		if len(c.Codes) > 0 {
			line += " [codes: " + strings.Join(c.Codes, ", ") + "]"
		}
		b.WriteString(line + "\n")
	}
	if t.MoreColumns > 0 {
		fmt.Fprintf(&b, "- +%d more columns\n", t.MoreColumns)
	}
	return b.String()
}

// markPurposesDone marks the tables of answered pass-1 requests as covered
// and copies a family representative's purpose to the other members that
// have no stored description.
func (c *compiler) markPurposesDone(reqs []Request, res map[string]Response) {
	for _, r := range reqs {
		if _, ok := res[r.ID]; !ok {
			continue
		}
		for _, tb := range r.Tables {
			members := []string{tb.Name}
			if f := c.famOf[tb.Name]; f != nil && f.rep() == tb.Name {
				members = f.Members
			}
			purpose := c.state.Tables[tb.Name].Purpose
			for _, t := range members {
				st := c.state.Tables[t]
				st.LLMDone = true
				if t != tb.Name {
					st.Purpose = ""
					if storedDescription(c.m.Tables[t].T) == "" {
						st.Purpose = purpose
					}
				}
				c.state.Tables[t] = st
			}
		}
	}
}

// shareFamilyPurposes gives new or changed members of a family the purpose
// pass 1 already wrote for the family's representative, at no cost.
func (c *compiler) shareFamilyPurposes() {
	for _, f := range c.fams {
		rep := c.state.Tables[f.rep()]
		if !rep.LLMDone {
			continue
		}
		for _, t := range f.Members[1:] {
			st := c.state.Tables[t]
			if st.LLMDone {
				continue
			}
			st.LLMDone = true
			if storedDescription(c.m.Tables[t].T) == "" {
				st.Purpose = rep.Purpose
			}
			c.state.Tables[t] = st
		}
	}
}

// groupEntries lists the tables to group: one entry per family, one per
// other table, in name order. With estimate set, a missing purpose is
// replaced by a stand-in of the size a purpose will have.
func (c *compiler) groupEntries(estimate bool) []GroupEntry {
	var out []GroupEntry
	seen := map[*family]bool{}
	for _, n := range c.m.Names {
		e := GroupEntry{Name: n, Members: []string{n}}
		if f := c.famOf[n]; f != nil {
			if seen[f] {
				continue
			}
			seen[f] = true
			e = GroupEntry{Name: f.Pattern, Members: f.Members}
		}
		rep := e.Members[0]
		if p, _ := c.purposeOf(rep); p != "" {
			e.Info = clipRunes(p, 160)
		} else if estimate {
			e.Info = strings.Repeat("x", groupEstimatePurposeRunes)
		} else {
			var cols []string
			for _, col := range c.m.Tables[rep].T.Columns {
				if len(cols) == 8 {
					break
				}
				cols = append(cols, col.Name)
			}
			e.Info = "columns: " + strings.Join(cols, ", ")
			if more := len(c.m.Tables[rep].T.Columns) - len(cols); more > 0 {
				e.Info += fmt.Sprintf(", +%d more", more)
			}
		}
		out = append(out, e)
	}
	return out
}

// groupingRequests is pass 2: one request per database, or chunks of
// maxGroupEntries entries for a longer list.
func (c *compiler) groupingRequests(estimate bool) []Request {
	entries := c.groupEntries(estimate)
	if len(entries) == 0 {
		return nil
	}
	parts := (len(entries) + maxGroupEntries - 1) / maxGroupEntries
	var reqs []Request
	for i := 0; i < len(entries); i += maxGroupEntries {
		chunk := entries[i:min(i+maxGroupEntries, len(entries))]
		r := Request{ID: "grouping-" + strconv.Itoa(len(reqs)+1), Kind: KindGrouping, Entries: chunk}
		r.Prompt = groupingPrompt(c.opt.Database, chunk, len(reqs)+1, parts)
		reqs = append(reqs, r)
	}
	return reqs
}

func groupingPrompt(database string, entries []GroupEntry, part, parts int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "These are the tables of the database %s. It has few or no foreign keys, so group its tables into areas by what they are about.\n", oneLine(database))
	b.WriteString("A line ending in \"×N\" is a family: N tables with the same columns that differ only by a date or number suffix; list a family by its pattern exactly as written.\n")
	if parts > 1 {
		fmt.Fprintf(&b, "This is part %d of %d of the table list; group only the tables listed here.\n", part, parts)
	}
	b.WriteString("Return JSON in this shape:\n")
	b.WriteString(`{"areas": [{"name": "2-4 words", "summary": "one sentence", "tables": ["<exact table or family pattern>", ...]}]}` + "\n")
	b.WriteString("- Make 5 to 40 areas (fewer when there are only a few tables), each with 1 to about 60 entries.\n")
	b.WriteString("- Group by what the tables are about (subject, source, level of detail), not by name alone.\n")
	b.WriteString("- Put every listed table or family in exactly one area, written exactly as listed; keep each family together.\n")
	b.WriteString("- name: 2 to 4 plain words. summary: one sentence, under 20 words.\n\nTables:\n")
	for _, e := range entries {
		line := "- " + e.Name
		if len(e.Members) > 1 {
			line += fmt.Sprintf(" ×%d", len(e.Members))
		}
		if e.Info != "" {
			line += ": " + oneLine(e.Info)
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}

// applyGrouping turns pass-2 replies into a grouping: names map back
// case-insensitively (tables and family patterns), families expand to their
// members, each table is placed once (first assignment wins), unknown names
// are ignored, and areas left empty are dropped. Tables in no area are not
// listed; they go to the "unassigned" area when the areas are built. Nil
// when no reply gave any area.
func (c *compiler) applyGrouping(reqs []Request, res map[string]Response) *Grouping {
	lookup := map[string][]string{}
	for _, n := range c.m.Names {
		if _, ok := lookup[strings.ToLower(n)]; !ok {
			lookup[strings.ToLower(n)] = []string{n}
		}
	}
	for _, f := range c.fams {
		lookup[strings.ToLower(f.Pattern)] = f.Members
	}
	g := &Grouping{TableSetHash: tableSetHash(c.m.Names), Areas: map[string]GroupArea{}}
	used := map[string]bool{"_removed": true, unassignedSlug: true}
	placed := map[string]bool{}
	for _, r := range reqs {
		resp, ok := res[r.ID]
		if !ok {
			continue
		}
		for _, ra := range resp.Areas {
			var members []string
			for _, name := range ra.Tables {
				key := strings.ToLower(strings.TrimSpace(name))
				ms, ok := lookup[key]
				if !ok {
					// "pattern ×N" copied with its count
					if i := strings.LastIndex(key, " ×"); i > 0 {
						ms = lookup[strings.TrimSpace(key[:i])]
					}
				}
				for _, t := range ms {
					if !placed[t] {
						placed[t] = true
						members = append(members, t)
					}
				}
			}
			if len(members) == 0 {
				continue
			}
			sort.Strings(members)
			name := clipRunes(oneLine(ra.Name), 60)
			if name == "" {
				name = "area"
			}
			slug := uniqueSlug(slugify(name), used)
			g.Areas[slug] = GroupArea{Name: name, Summary: clipRunes(oneLine(ra.Summary), 200), Tables: members}
		}
	}
	if len(g.Areas) == 0 {
		return nil
	}
	return g
}
