package folder

import (
	"sort"
	"strconv"
	"strings"
)

// Families: tables that are one table split by a date, year or number, such
// as ga_sessions_20160801 … ga_sessions_20170801 or COUNTY_2015_1YR …
// COUNTY_2018_5YR. A table name is read as text parts and digit runs; tables
// whose text parts are identical (case-insensitively, schema prefix included,
// so "S.T_2015" and "U.T_2015" never meet), whose digit runs differ somewhere,
// and whose column-name lists are identical form a family when there are at
// least minFamilySize of them. The pattern shows a placeholder at each digit
// position that varies across the members and keeps the digits that do not
// (CONGRESS_DISTRICT_115 stays literal in a family that varies elsewhere).
// The LLM prompts show a family as one line, and its purpose is copied to
// every member.
const minFamilySize = 3

type family struct {
	Pattern string   // e.g. "ga_sessions_<YYYYMMDD>", "COUNTY_<YYYY>_<N>YR"
	Members []string // sorted; Members[0] stands for the family
}

func (f *family) rep() string { return f.Members[0] }

// splitNameDigits splits a name into its text parts and digit runs:
// "COUNTY_2015_1YR" → texts ["COUNTY_", "_", "YR"], runs ["2015", "1"]. There
// is always one more text part than runs (text parts may be empty). ok is
// false for a name without digits or without any letters.
func splitNameDigits(name string) (texts, runs []string, ok bool) {
	var cur strings.Builder
	inDigits := false
	letters := false // in the table's own name, after any "SCHEMA." prefix
	own := strings.LastIndexByte(name, '.') + 1
	for i := 0; i < len(name); i++ {
		c := name[i]
		isDigit := c >= '0' && c <= '9'
		if isDigit != inDigits {
			if inDigits {
				runs = append(runs, cur.String())
			} else {
				texts = append(texts, cur.String())
			}
			cur.Reset()
			inDigits = isDigit
		}
		if i >= own && ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			letters = true
		}
		cur.WriteByte(c)
	}
	if inDigits {
		runs = append(runs, cur.String())
		texts = append(texts, "")
	} else {
		texts = append(texts, cur.String())
	}
	if len(runs) == 0 || !letters {
		return nil, nil, false
	}
	return texts, runs, true
}

// familyPlaceholder names one digit position of a family: <YYYYMMDD>,
// <YYYYMM> or <YYYY> when every run there looks like that kind of date, else
// <N>.
func familyPlaceholder(runs []string) string {
	n := len(runs[0])
	for _, r := range runs {
		if len(r) != n || !(strings.HasPrefix(r, "19") || strings.HasPrefix(r, "20")) {
			return "<N>"
		}
	}
	switch n {
	case 8:
		return "<YYYYMMDD>"
	case 6:
		return "<YYYYMM>"
	case 4:
		return "<YYYY>"
	}
	return "<N>"
}

// familyPattern builds the pattern of a family from its members' text parts
// (identical up to case; the first member's spelling is used) and digit runs.
// varied reports whether any digit position differs across members.
func familyPattern(texts []string, runs [][]string) (pattern string, varied bool) {
	var b strings.Builder
	for i, t := range texts {
		b.WriteString(t)
		if i == len(texts)-1 {
			break
		}
		col := make([]string, len(runs))
		same := true
		for k, r := range runs {
			col[k] = r[i]
			if r[i] != runs[0][i] {
				same = false
			}
		}
		if same {
			b.WriteString(col[0])
		} else {
			varied = true
			b.WriteString(familyPlaceholder(col))
		}
	}
	return b.String(), varied
}

// familyMinJaccard: a table joins a family when its column-name set shares
// at least this Jaccard score with the family's first member. Real date or
// year splits reorder columns and add or drop a few between periods (census
// tables: 245 to 252 columns across years), so exact lists are too strict.
const familyMinJaccard = 0.9

func columnSet(t *tableInfo) map[string]bool {
	s := make(map[string]bool, len(t.T.Columns))
	for _, c := range t.T.Columns {
		s[strings.ToLower(c.Name)] = true
	}
	return s
}

func jaccard(a, b map[string]bool) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 1
	}
	shared := 0
	for k := range a {
		if b[k] {
			shared++
		}
	}
	return float64(shared) / float64(len(a)+len(b)-shared)
}

// findFamilies returns the families of the model, sorted by pattern, and a
// map from each member to its family. Patterns are unique: a second family
// with the same name pattern (other columns) gets "#2", and so on.
func findFamilies(m *model) ([]*family, map[string]*family) {
	type group struct {
		texts   []string
		repCols map[string]bool
		members []string
		runs    [][]string
	}
	byName := map[string][]*group{} // name key → column clusters, in order
	var nameKeys []string
	for _, n := range m.Names { // sorted, so clusters are stable
		texts, runs, ok := splitNameDigits(n)
		if !ok {
			continue
		}
		cols := columnSet(m.Tables[n])
		nk := strings.ToLower(strings.Join(texts, "\x02"))
		if _, seen := byName[nk]; !seen {
			nameKeys = append(nameKeys, nk)
		}
		var g *group
		for _, c := range byName[nk] {
			if jaccard(c.repCols, cols) >= familyMinJaccard {
				g = c
				break
			}
		}
		if g == nil {
			g = &group{texts: texts, repCols: cols}
			byName[nk] = append(byName[nk], g)
		}
		g.members = append(g.members, n)
		g.runs = append(g.runs, runs)
	}
	sort.Strings(nameKeys)
	groups := map[string]*group{}
	var keys []string
	for _, nk := range nameKeys {
		for i, g := range byName[nk] {
			k := nk + "\x00" + strconv.Itoa(i)
			groups[k] = g
			keys = append(keys, k)
		}
	}
	var fams []*family
	for _, k := range keys {
		g := groups[k]
		if len(g.members) < minFamilySize {
			continue
		}
		// Sort members and their runs together.
		idx := make([]int, len(g.members))
		for i := range idx {
			idx[i] = i
		}
		sort.Slice(idx, func(a, b int) bool { return g.members[idx[a]] < g.members[idx[b]] })
		members := make([]string, len(idx))
		runs := make([][]string, len(idx))
		for i, j := range idx {
			members[i], runs[i] = g.members[j], g.runs[j]
		}
		pattern, varied := familyPattern(g.texts, runs)
		if !varied {
			continue // same name up to case: not a family
		}
		fams = append(fams, &family{Pattern: pattern, Members: members})
	}
	sort.SliceStable(fams, func(i, j int) bool {
		if fams[i].Pattern != fams[j].Pattern {
			return fams[i].Pattern < fams[j].Pattern
		}
		return fams[i].rep() < fams[j].rep()
	})
	seen := map[string]int{}
	of := map[string]*family{}
	for _, f := range fams {
		key := strings.ToLower(f.Pattern)
		seen[key]++
		if n := seen[key]; n > 1 {
			f.Pattern += "#" + strconv.Itoa(n)
		}
		for _, t := range f.Members {
			of[t] = f
		}
	}
	return fams, of
}
