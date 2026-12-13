package folder

import (
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/SrabanMondal/text2sql/internal/db"
)

// Similar-table detection: two tables are noted as similar when their names
// share a stem and their column-name sets overlap with a Jaccard score of at
// least minJaccard. This catches archive, staging and backup copies without
// any list of known suffixes.
const (
	minJaccard        = 0.8
	maxSimilarPerPage = 5
)

type similarNote struct {
	Other  string
	Shared int     // column names in common
	Total  int     // this table's column count
	Others int     // the other table's column count
	Score  float64 // Jaccard
	// Longer is +1 when this table's name has more words than the other's
	// (so it is the likely copy), -1 when fewer, 0 when equal.
	Longer int
	// Rows and OtherRows are the row counts of this table and the other one,
	// -1 when not known (no profile, or a privacy mode without counts).
	Rows, OtherRows int64
}

func (s similarNote) text(self string) string {
	cols := fmt.Sprintf("same %d columns", s.Total)
	if s.Shared != s.Total || s.Total != s.Others {
		cols = fmt.Sprintf("%d columns in common; %s has %d, %s has %d", s.Shared, self, s.Total, s.Other, s.Others)
	}
	rows := ""
	if s.Rows >= 0 && s.OtherRows >= 0 {
		rows = fmt.Sprintf(" Rows: %s %s, %s %s.", self, formatCount(s.Rows), s.Other, formatCount(s.OtherRows))
	}
	switch s.Longer {
	case 1:
		return fmt.Sprintf("%s looks like a copy of %s (%s).%s Use %s unless the question asks for %s.", self, s.Other, cols, rows, s.Other, self)
	case -1:
		return fmt.Sprintf("%s looks like a copy of %s (%s).%s Use %s unless the question asks for %s.", s.Other, self, cols, rows, self, s.Other)
	}
	return fmt.Sprintf("%s and %s look like copies of one table (%s).%s", self, s.Other, cols, rows)
}

// copyOf is the table this one looks like a copy of (its name is longer and
// its columns match), or "" when it is not a copy.
func (ti *tableInfo) copyOf() string {
	for _, s := range ti.Similar {
		if s.Longer == 1 {
			return s.Other
		}
	}
	return ""
}

// findAreaCopies marks an area as a look-alike of another when at least two,
// and at least half, of its tables are copies of tables in that one other
// area, e.g. a whole
// imported or snapshot set of tables (races_formula_1, drivers_formula_1, ...
// beside races, drivers, ...). The map then points to the original area.
func findAreaCopies(m *model) {
	for _, a := range m.Areas {
		count := map[*area]int{}
		for _, t := range a.Tables {
			if o := m.Tables[t].copyOf(); o != "" {
				if oa := m.Tables[o].Area; oa != a {
					count[oa]++
				}
			}
		}
		var best *area
		for oa, n := range count {
			if best == nil || n > count[best] || (n == count[best] && oa.Slug < best.Slug) {
				best = oa
			}
		}
		// At least two copied tables: one shared table (a "student" table in
		// two unrelated schemas) is not a copied set.
		if best != nil && count[best] >= 2 && 2*count[best] >= len(a.Tables) {
			a.CopyOf, a.CopyCount = best, count[best]
		}
	}
}

// copyLabel is the map's warning for a look-alike area, "" for others.
func (a *area) copyLabel() string {
	if a.CopyOf == nil {
		return ""
	}
	return fmt.Sprintf("LOOK-ALIKE of %s/ (%d of %d tables copy tables there; use %s/ unless the question asks for these)",
		a.CopyOf.Slug, a.CopyCount, len(a.Tables), a.CopyOf.Slug)
}

// nameTokens splits a table name into lower-case word tokens, breaking at
// punctuation, letter/digit boundaries and camelCase humps, and dropping
// pure numbers (years, versions).
func nameTokens(name string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) == 0 {
			return
		}
		w := strings.ToLower(string(cur))
		cur = cur[:0]
		if strings.IndexFunc(w, func(r rune) bool { return !unicode.IsDigit(r) }) < 0 {
			return
		}
		out = append(out, w)
	}
	rs := []rune(name)
	for i, r := range rs {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if i > 0 && len(cur) > 0 {
			p := rs[i-1]
			if unicode.IsDigit(p) != unicode.IsDigit(r) || (unicode.IsLower(p) && unicode.IsUpper(r)) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return out
}

// stem is a token with a plural "s" removed.
func stem(tok string) string {
	if len(tok) > 3 && strings.HasSuffix(tok, "s") && !strings.HasSuffix(tok, "ss") {
		return tok[:len(tok)-1]
	}
	return tok
}

// shareStem reports whether two token lists name the same thing: the
// shorter list (stemmed) appears, in order and contiguous, in the longer one
// ("orders" in "orders_archive_2019", "frpm" in "stg_frpm").
func shareStem(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if len(a) > len(b) {
		a, b = b, a
	}
outer:
	for off := 0; off+len(a) <= len(b); off++ {
		for i := range a {
			if stem(a[i]) != stem(b[off+i]) {
				continue outer
			}
		}
		return true
	}
	return false
}

// findSimilar notes similar tables. Tables in skip are left out: the
// non-representative members of families (llm area mode), which would
// otherwise be compared pairwise, thousands of times for a big family.
func findSimilar(m *model, skip map[string]bool) {
	type entry struct {
		name string
		toks []string
		cols map[string]bool
	}
	var entries []entry
	byToken := map[string][]int{} // stemmed token -> entries holding it
	for _, n := range m.Names {
		if skip[n] {
			continue
		}
		toks := nameTokens(n)
		if len(toks) == 0 {
			continue
		}
		cols := map[string]bool{}
		for _, c := range m.Tables[n].T.Columns {
			cols[strings.ToLower(c.Name)] = true
		}
		if len(cols) == 0 {
			continue
		}
		idx := len(entries)
		entries = append(entries, entry{n, toks, cols})
		seen := map[string]bool{}
		for _, t := range toks {
			if s := stem(t); !seen[s] {
				seen[s] = true
				byToken[s] = append(byToken[s], idx)
			}
		}
	}
	// Candidate pairs share a token; each pair is checked once, in order.
	checked := map[[2]int]bool{}
	for i, a := range entries {
		for _, t := range a.toks {
			for _, j := range byToken[stem(t)] {
				if j <= i || checked[[2]int{i, j}] {
					continue
				}
				checked[[2]int{i, j}] = true
				b := entries[j]
				if !shareStem(a.toks, b.toks) {
					continue
				}
				shared := 0
				for c := range a.cols {
					if b.cols[c] {
						shared++
					}
				}
				score := float64(shared) / float64(len(a.cols)+len(b.cols)-shared)
				if score < minJaccard {
					continue
				}
				longer := 0
				if len(a.toks) > len(b.toks) {
					longer = 1
				} else if len(a.toks) < len(b.toks) {
					longer = -1
				}
				ta, tb := m.Tables[a.name], m.Tables[b.name]
				ra, rb := knownRows(ta.T), knownRows(tb.T)
				ta.Similar = append(ta.Similar, similarNote{Other: b.name, Shared: shared, Total: len(a.cols), Others: len(b.cols), Score: score, Longer: longer, Rows: ra, OtherRows: rb})
				tb.Similar = append(tb.Similar, similarNote{Other: a.name, Shared: shared, Total: len(b.cols), Others: len(a.cols), Score: score, Longer: -longer, Rows: rb, OtherRows: ra})
			}
		}
	}
	for _, n := range m.Names {
		s := m.Tables[n].Similar
		sort.Slice(s, func(i, j int) bool {
			if s[i].Score != s[j].Score {
				return s[i].Score > s[j].Score
			}
			return s[i].Other < s[j].Other
		})
	}
}

func knownRows(t db.TableSchema) int64 {
	if n, ok := tableRows(t); ok {
		return n
	}
	return -1
}
