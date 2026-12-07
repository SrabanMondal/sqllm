package server

import (
	"regexp"
	"strconv"
	"strings"
)

// Present kinds: how the page should draw a result.
const (
	PresentNumber = "number"
	PresentBar    = "bar"
	PresentLine   = "line"
	PresentTable  = "table"
)

// Chart size limits for bar and line.
const (
	chartMinRows = 2
	chartMaxRows = 30
)

// PresentData says how to draw a result. Label and Value are column indexes
// (-1 when unused); LabelColumn and ValueColumn are their names.
type PresentData struct {
	Kind        string `json:"kind"`
	Label       int    `json:"label"`
	Value       int    `json:"value"`
	LabelColumn string `json:"label_column,omitempty"`
	ValueColumn string `json:"value_column,omitempty"`
}

// ChoosePresentation picks the presentation from the result's shape:
//   - one row by one column: number;
//   - two columns, one numeric and the other a label or date, 2 to 30 rows
//     with distinct labels: bar, or line when the labels are years or dates in
//     order;
//   - anything else: table.
func ChoosePresentation(columns []string, rows [][]string) PresentData {
	table := PresentData{Kind: PresentTable, Label: -1, Value: -1}
	if len(columns) == 1 && len(rows) == 1 {
		return PresentData{Kind: PresentNumber, Label: -1, Value: 0, ValueColumn: columns[0]}
	}
	if len(columns) != 2 || len(rows) < chartMinRows || len(rows) > chartMaxRows {
		return table
	}
	col := func(i int) []string {
		out := make([]string, len(rows))
		for r, row := range rows {
			if i < len(row) {
				out[r] = row[i]
			}
		}
		return out
	}
	a, b := col(0), col(1)
	numA, numB := allNumeric(a), allNumeric(b)
	dateA, dateB := allDateLike(a), allDateLike(b)

	label, value := -1, -1
	switch {
	case numA && numB:
		// Both numeric: a year or date column is the label, else the first.
		switch {
		case dateA:
			label, value = 0, 1
		case dateB:
			label, value = 1, 0
		default:
			label, value = 0, 1
		}
	case numB:
		label, value = 0, 1
	case numA:
		label, value = 1, 0
	default:
		return table
	}
	labels := col(label)
	if !distinct(labels) {
		return table
	}
	kind := PresentBar
	if allDateLike(labels) && ordered(labels) {
		kind = PresentLine
	}
	return PresentData{Kind: kind, Label: label, Value: value, LabelColumn: columns[label], ValueColumn: columns[value]}
}

func allNumeric(vals []string) bool {
	for _, v := range vals {
		if _, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err != nil {
			return false
		}
	}
	return len(vals) > 0
}

var dateLikeRe = regexp.MustCompile(`^(1[5-9]\d\d|2\d\d\d)(-(0[1-9]|1[0-2])(-(0[1-9]|[12]\d|3[01]))?([ T]\d\d:\d\d(:\d\d)?.*)?)?$`)

// allDateLike reports whether every value is a year (1500-2999), a year-month
// or a date (ISO forms, optionally with a time).
func allDateLike(vals []string) bool {
	for _, v := range vals {
		if !dateLikeRe.MatchString(strings.TrimSpace(v)) {
			return false
		}
	}
	return len(vals) > 0
}

// ordered reports whether year or ISO date strings are strictly ascending or
// strictly descending (four-digit years and ISO dates sort as text).
func ordered(vals []string) bool {
	less := func(x, y string) bool { return strings.TrimSpace(x) < strings.TrimSpace(y) }
	asc, desc := true, true
	for i := 1; i < len(vals); i++ {
		if !less(vals[i-1], vals[i]) {
			asc = false
		}
		if !less(vals[i], vals[i-1]) {
			desc = false
		}
	}
	return asc || desc
}

func distinct(vals []string) bool {
	seen := make(map[string]bool, len(vals))
	for _, v := range vals {
		if seen[v] {
			return false
		}
		seen[v] = true
	}
	return true
}
