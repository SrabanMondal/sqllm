package folder

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/profile"
)

// edge is one foreign key between two tables of the schema.
type edge struct {
	From, FromCol, To, ToCol string
}

func (e edge) String() string { return e.From + "." + e.FromCol + " = " + e.To + "." + e.ToCol }

func lessEdge(a, b edge) bool {
	if a.From != b.From {
		return a.From < b.From
	}
	if a.FromCol != b.FromCol {
		return a.FromCol < b.FromCol
	}
	if a.To != b.To {
		return a.To < b.To
	}
	return a.ToCol < b.ToCol
}

// tableInfo is one table as the compiler sees it.
type tableInfo struct {
	T        db.TableSchema // profiles already cut down to the privacy mode
	Hash     string         // content hash (schema, descriptions, visible profile)
	Area     *area
	File     string // page path, e.g. "schools/frpm.md"
	Out, In  []edge // foreign keys to and from tables of the schema
	Dangling []db.ForeignKey
	Degree   int
	Similar  []similarNote
}

// area is one connected component of the undirected foreign-key graph.
type area struct {
	Slug    string
	Central string
	Tables  []string // sorted
	Edges   []edge   // sorted, inside the area
	Hash    string   // hash of member table hashes
	// CopyOf is the area this one looks like a copy of (findAreaCopies), and
	// CopyCount how many of its tables copy tables there.
	CopyOf    *area
	CopyCount int
}

func (a *area) single() bool { return len(a.Tables) == 1 }

// model is the whole compiled schema, before rendering.
type model struct {
	Tables map[string]*tableInfo
	Names  []string // sorted table names
	Areas  []*area  // sorted: larger first, then slug
}

// buildModel restricts profiles to the privacy mode, hashes every table,
// groups tables into foreign-key areas and assigns file paths.
func buildModel(tables []db.TableSchema, privacy string) *model {
	m, groups := buildGraph(tables, privacy)
	findSimilar(m, nil)
	layoutAreas(m, groups)
	findAreaCopies(m)
	return m
}

// buildGraph restricts profiles to the privacy mode, hashes every table,
// links the foreign keys and returns the connected components of the
// foreign-key graph as unsorted, unnamed areas.
func buildGraph(tables []db.TableSchema, privacy string) (*model, []*area) {
	m := &model{Tables: make(map[string]*tableInfo, len(tables))}
	lower := map[string]string{}
	for _, t := range tables {
		cols := make([]db.ColumnData, len(t.Columns))
		for i, c := range t.Columns {
			cols[i] = profile.Restrict(c, privacy)
		}
		t.Columns = cols
		t.Embedding = nil
		ti := &tableInfo{T: t}
		ti.Hash = tableHash(t)
		m.Tables[t.TableName] = ti
		m.Names = append(m.Names, t.TableName)
		if _, ok := lower[strings.ToLower(t.TableName)]; !ok {
			lower[strings.ToLower(t.TableName)] = t.TableName
		}
	}
	sort.Strings(m.Names)

	resolve := func(name string) (string, bool) {
		if _, ok := m.Tables[name]; ok {
			return name, true
		}
		n, ok := lower[strings.ToLower(name)]
		return n, ok
	}

	// Edges and union-find over them.
	parent := map[string]string{}
	var find func(string) string
	find = func(x string) string {
		for parent[x] != "" && parent[x] != x {
			x = parent[x]
		}
		return x
	}
	union := func(a, b string) {
		ra, rb := find(a), find(b)
		if ra == rb {
			return
		}
		if ra < rb {
			parent[rb] = ra
		} else {
			parent[ra] = rb
		}
	}
	for _, n := range m.Names {
		parent[n] = n
	}
	seen := map[edge]bool{}
	for _, n := range m.Names {
		ti := m.Tables[n]
		for _, fk := range ti.T.ForeignKeys {
			to, ok := resolve(fk.ToTable)
			if !ok {
				ti.Dangling = append(ti.Dangling, fk)
				continue
			}
			e := edge{From: n, FromCol: fk.FromColumn, To: to, ToCol: fk.ToColumn}
			if seen[e] {
				continue
			}
			seen[e] = true
			ti.Out = append(ti.Out, e)
			m.Tables[to].In = append(m.Tables[to].In, e)
			if to != n {
				ti.Degree++
				m.Tables[to].Degree++
				union(n, to)
			}
		}
	}
	for _, n := range m.Names {
		ti := m.Tables[n]
		sort.Slice(ti.Out, func(i, j int) bool { return lessEdge(ti.Out[i], ti.Out[j]) })
		sort.Slice(ti.In, func(i, j int) bool { return lessEdge(ti.In[i], ti.In[j]) })
	}

	// Components.
	groups := map[string][]string{}
	for _, n := range m.Names {
		r := find(n)
		groups[r] = append(groups[r], n)
	}
	var areas []*area
	for _, members := range groups {
		areas = append(areas, newArea(m, members))
	}
	return m, areas
}

// newArea makes an area of the given tables: sorted members, the central
// table, the foreign keys inside it and its hash.
func newArea(m *model, members []string) *area {
	sort.Strings(members)
	a := &area{Tables: members, Central: centralTable(members, m.Tables)}
	set := map[string]bool{}
	for _, t := range members {
		set[t] = true
	}
	hashes := make([]string, 0, len(members))
	for _, t := range members {
		hashes = append(hashes, t+":"+m.Tables[t].Hash)
		for _, e := range m.Tables[t].Out {
			if set[e.To] {
				a.Edges = append(a.Edges, e)
			}
		}
	}
	sort.Slice(a.Edges, func(i, j int) bool { return lessEdge(a.Edges[i], a.Edges[j]) })
	a.Hash = shortHash(strings.Join(hashes, "\n"))
	return a
}

// multiTableShare is the share of tables that sit in multi-table areas.
func multiTableShare(areas []*area, tables int) float64 {
	if tables == 0 {
		return 0
	}
	n := 0
	for _, a := range areas {
		if !a.single() {
			n += len(a.Tables)
		}
	}
	return float64(n) / float64(tables)
}

// layoutAreas sorts the areas (larger first, then by central table), gives
// each area without a slug one made from its central table, and assigns
// every table its page path. Slugs and paths are unique
// case-insensitively (Windows, macOS). Areas with a slug already set (from
// a saved grouping) keep it.
func layoutAreas(m *model, areas []*area) {
	sort.Slice(areas, func(i, j int) bool {
		a, b := areas[i], areas[j]
		if len(a.Tables) != len(b.Tables) {
			return len(a.Tables) > len(b.Tables)
		}
		if la, lb := strings.ToLower(a.Central), strings.ToLower(b.Central); la != lb {
			return la < lb
		}
		if a.Central != b.Central {
			return a.Central < b.Central
		}
		return a.Slug < b.Slug
	})
	m.Areas = areas
	usedArea := map[string]bool{"_removed": true}
	for _, a := range m.Areas {
		if a.Slug != "" {
			usedArea[a.Slug] = true
		}
	}
	for _, a := range m.Areas {
		if a.Slug == "" {
			a.Slug = uniqueSlug(slugify(a.Central), usedArea)
		}
		usedFile := map[string]bool{"_area": true}
		for _, t := range a.Tables {
			ti := m.Tables[t]
			ti.Area = a
			ti.File = a.Slug + "/" + uniqueSlug(slugify(t), usedFile) + ".md"
		}
	}
}

// centralTable is the member with the highest foreign-key degree, then the
// alphabetically first.
func centralTable(members []string, tables map[string]*tableInfo) string {
	best := members[0]
	for _, t := range members[1:] {
		d, bd := tables[t].Degree, tables[best].Degree
		if d > bd || (d == bd && strings.ToLower(t) < strings.ToLower(best)) {
			best = t
		}
	}
	return best
}

var reservedNames = map[string]bool{
	"con": true, "prn": true, "aux": true, "nul": true,
	"com1": true, "com2": true, "com3": true, "com4": true, "com5": true, "com6": true, "com7": true, "com8": true, "com9": true,
	"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true, "lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true,
}

// slugify makes a filesystem-safe, lower-case name: letters, digits, '_'
// and '-'; never empty, never starting with '_' (kept for sqllm's own files)
// and never a reserved Windows device name.
func slugify(name string) string {
	var b strings.Builder
	lastUnderscore := false
	for _, r := range strings.ToLower(name) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-':
			b.WriteRune(r)
			lastUnderscore = false
		default:
			if !lastUnderscore {
				b.WriteByte('_')
				lastUnderscore = true
			}
		}
	}
	s := strings.Trim(b.String(), "_-")
	if len(s) > 60 {
		s = strings.TrimRight(s[:60], "_-")
	}
	if s == "" {
		s = "table"
	}
	if reservedNames[s] {
		s += "_"
	}
	return s
}

func uniqueSlug(base string, used map[string]bool) string {
	s := base
	for i := 2; used[s]; i++ {
		s = base + "-" + strconv.Itoa(i)
	}
	used[s] = true
	return s
}

// tableHash hashes what a table page shows, so a changed description or
// profile counts as a change even when the schema hash does not move.
func tableHash(t db.TableSchema) string {
	t.Embedding = nil
	t.IntentConfidence = 0
	t.SchemaHash = ""
	fks := append([]db.ForeignKey(nil), t.ForeignKeys...)
	sort.Slice(fks, func(i, j int) bool {
		a, b := fks[i], fks[j]
		return a.FromColumn+"\x00"+a.ToTable+"\x00"+a.ToColumn < b.FromColumn+"\x00"+b.ToTable+"\x00"+b.ToColumn
	})
	t.ForeignKeys = fks
	data, _ := json.Marshal(t)
	return shortHash(string(data))
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}
