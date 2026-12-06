package bench

import (
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ColumnDesc is a dataset's human description of one column.
type ColumnDesc struct {
	Original    string // column name as written in the description
	Expanded    string // spelled-out column name
	Description string
	Format      string
	Values      string // value meanings, e.g. "0 = no, 1 = yes"
}

// Describer is implemented by datasets that ship column descriptions.
// ColumnDescriptions returns the descriptions of one table keyed by the
// lower-cased column name; a table without descriptions gives an empty map.
type Describer interface {
	ColumnDescriptions(dbID, table string) (map[string]ColumnDesc, error)
}

// Hint turns one description into a short semantic hint (at most 240 runes).
func (d ColumnDesc) Hint() string {
	parts := make([]string, 0, 3)
	if d.Expanded != "" && !strings.EqualFold(d.Expanded, d.Original) {
		parts = append(parts, d.Expanded)
	}
	if d.Description != "" && !strings.EqualFold(d.Description, d.Original) && !strings.EqualFold(d.Description, d.Expanded) {
		parts = append(parts, d.Description)
	}
	if d.Values != "" {
		parts = append(parts, "values: "+d.Values)
	}
	return truncate(strings.Join(parts, "; "), 240)
}

// truncate collapses whitespace and cuts s to n runes, adding "...".
func truncate(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

// utf8BOM is stripped from CSV fields (some BIRD files start with one).
var utf8BOM = string([]byte{0xEF, 0xBB, 0xBF})

// ColumnDescriptions reads <DescRoot>/<db>/database_description/<table>.csv
// (file name matched case-insensitively). A missing folder or file gives an
// empty map.
func (b BIRD) ColumnDescriptions(dbID, table string) (map[string]ColumnDesc, error) {
	root := b.DescRoot
	if strings.TrimSpace(root) == "" {
		root = b.DBRoot
	}
	descDir := filepath.Join(root, dbID, "database_description")
	entries, err := os.ReadDir(descDir)
	if err != nil {
		return map[string]ColumnDesc{}, nil
	}

	var file string
	for _, e := range entries {
		name := e.Name()
		if strings.EqualFold(strings.TrimSuffix(name, filepath.Ext(name)), table) && strings.EqualFold(filepath.Ext(name), ".csv") {
			file = filepath.Join(descDir, name)
			break
		}
	}
	if file == "" {
		return map[string]ColumnDesc{}, nil
	}

	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	r := csv.NewReader(f)
	r.LazyQuotes = true
	r.FieldsPerRecord = -1
	r.TrimLeadingSpace = true

	out := map[string]ColumnDesc{}
	header := true
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		if header {
			header = false
			continue
		}
		get := func(i int) string {
			if i < len(rec) {
				return strings.TrimSpace(strings.TrimPrefix(rec[i], utf8BOM))
			}
			return ""
		}
		d := ColumnDesc{Original: get(0), Expanded: get(1), Description: get(2), Format: get(3), Values: get(4)}
		if d.Original == "" {
			continue
		}
		out[strings.ToLower(d.Original)] = d
	}
	return out, nil
}
