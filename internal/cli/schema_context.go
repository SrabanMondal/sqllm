package cli

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/profile"
)

// DefaultContextBudget is the schema-context budget, in estimated tokens,
// used when AskPipelineInput.ContextBudget is 0 (PLAN.md Decisions: 8k to
// start, tuned from data later).
const DefaultContextBudget = 8000

// estimateTokens estimates how many model tokens a piece of rendered text
// costs, as ceil(characters / 3).
//
// Tokenizers average about 4 characters per token on English prose, but
// schema text is dense with identifiers, underscores, digits and punctuation,
// which split into shorter tokens (about 3 to 3.5 characters each). Dividing
// by 3 errs on the high side, so a context that fits the estimate fits the
// real budget. Characters are counted as runes, not bytes.
func estimateTokens(s string) int {
	n := utf8.RuneCountInString(s)
	return (n + 2) / 3
}

// tableRenderOptions controls how a table is rendered into prompt context.
type tableRenderOptions struct {
	// Profiles adds each column's data profile (values, ranges, NULL share)
	// and the table's row count, when the store holds them.
	Profiles bool
	// Privacy, when set, is the mode of the current run. Profiles stored by a
	// looser scan are cut down to it before rendering (see restrictForPrivacy).
	Privacy string
}

// restrictForPrivacy returns col with its profile cut down to mode, so a
// profile made under a looser privacy mode never shows more than the current
// run allows. "" and samples-unmasked leave it unchanged.
func restrictForPrivacy(col db.ColumnData, mode string) db.ColumnData {
	p := col.Profile
	if p == nil || mode == "" || mode == db.PrivacySamplesUnmasked {
		return col
	}
	cp := *p
	switch mode {
	case db.PrivacySchema:
		col.Profile = nil
		return col
	case db.PrivacyShape:
		cp.TopValues = nil
		if !numberOrISODate(cp.Min) || !numberOrISODate(cp.Max) {
			cp.Min, cp.Max = "", ""
		}
	default: // samples: mask personal-looking columns even if the scan did not
		personal := profile.PersonalName(col.Name)
		for _, v := range cp.TopValues {
			if profile.LooksPersonalValue(v.Value) {
				personal = true
			}
		}
		if personal {
			cp.Masked, cp.TopValues, cp.Min, cp.Max = true, nil, "", ""
		}
	}
	col.Profile = &cp
	return col
}

func numberOrISODate(s string) bool {
	if s == "" {
		return false
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return true
	}
	return len(s) >= 10 && s[4] == '-' && s[7] == '-' && s[0] >= '0' && s[0] <= '9'
}

// intentLookup returns a referenced table's intent ("" when unknown).
type intentLookup func(table string) string

// intentsFromTables builds an intentLookup over an in-memory table list, so
// rendering a whole schema needs no store round trip per foreign key.
func intentsFromTables(tables []db.TableSchema) intentLookup {
	exact := make(map[string]string, len(tables))
	lower := make(map[string]string, len(tables))
	for _, t := range tables {
		exact[t.TableName] = t.Intent
		lower[strings.ToLower(t.TableName)] = t.Intent
	}
	return func(name string) string {
		if v, ok := exact[name]; ok {
			return v
		}
		return lower[strings.ToLower(name)]
	}
}

// renderTableContext renders one table in full: every column, its hint and
// keys, and the table's foreign keys. With profiles off the output is
// byte-identical to buildFullTableContext (the legacy format). With profiles
// on, PK/FK markers move before the comment and the comment carries the
// hint and the profile: "- SEX (TEXT) // gender; 3 distinct: 'F' 52%, ...".
func renderTableContext(t db.TableSchema, intentOf intentLookup, opt tableRenderOptions) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("-- Table: %s", t.TableName))
	if opt.Profiles {
		if rows, ok := tableRowCount(t); ok {
			b.WriteString(fmt.Sprintf(" (%s rows)", formatCount(rows)))
		}
	}
	b.WriteString("\n")
	if t.Intent != "" {
		b.WriteString(fmt.Sprintf("Intent: %s\n", oneLine(t.Intent)))
	}

	b.WriteString("Columns:\n")
	for _, col := range t.Columns {
		b.WriteString(renderColumnLine(col, opt))
		b.WriteString("\n")
	}

	if len(t.ForeignKeys) > 0 {
		b.WriteString("Foreign Keys:\n")
		for _, fk := range t.ForeignKeys {
			refIntent := "unknown"
			if intentOf != nil {
				if v := intentOf(fk.ToTable); v != "" {
					refIntent = oneLine(v)
				}
			}
			b.WriteString(fmt.Sprintf("  - %s → %s.%s (Intent: %s)\n", fk.FromColumn, fk.ToTable, fk.ToColumn, refIntent))
		}
	}
	return b.String()
}

func renderColumnLine(col db.ColumnData, opt tableRenderOptions) string {
	hint := strings.TrimSpace(col.SemanticHint)
	keys := ""
	if col.PrimaryKey {
		keys += " PK"
	}
	if col.IsForeignKey {
		keys += fmt.Sprintf(" FK→%s.%s", col.RefTable, col.RefColumn)
	}

	profile := ""
	if opt.Profiles {
		profile = renderColumnProfile(restrictForPrivacy(col, opt.Privacy))
	}
	if profile == "" {
		// Legacy layout, unchanged.
		line := fmt.Sprintf("  - %s (%s)", col.Name, col.Type)
		if hint != "" {
			line += fmt.Sprintf(" // %s", oneLine(hint))
		}
		return line + keys
	}

	line := fmt.Sprintf("  - %s (%s)%s // ", col.Name, col.Type, keys)
	if hint != "" {
		line += oneLine(hint) + "; "
	}
	return line + profile
}

// Profile rendering limits.
const (
	maxProfileRunes    = 160 // whole profile comment of one column
	maxValueRunes      = 30  // one shown value
	maxShownValues     = 6   // values listed when the column has few distinct values
	maxExampleValues   = 3   // "e.g." values when it has many
	notableShare       = 0.005
	fullListDistinctUp = 10 // list every value (with shares) up to this many distinct
)

// renderColumnProfile turns a column profile into a short comment, or ""
// when there is no profile or nothing worth saying. Shapes:
//
//	3 distinct: 'F' 52%, 'M' 41%, '' 7%
//	range 1950..2017, 2% null
//	1000+ distinct; e.g. 'Flying', 'Flying,Trample'
//	personal data, values hidden
func renderColumnProfile(col db.ColumnData) string {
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
	numeric := isNumericType(col.Type)

	var parts []string
	nullShown, emptyShown := false, false

	switch {
	case p.Masked:
		parts = append(parts, "personal data, values hidden")

	case len(p.TopValues) > 0 && !p.DistinctCapped && p.DistinctCount <= fullListDistinctUp:
		// Few distinct values: list them with their share of sampled rows.
		vals := make([]string, 0, len(p.TopValues))
		for i, v := range p.TopValues {
			if i >= maxShownValues {
				break
			}
			if v.Value == "" {
				emptyShown = true
			}
			vals = append(vals, formatValue(v.Value, numeric)+" "+formatShare(float64(v.Count)/float64(p.SampledRows)))
		}
		if p.NullFraction >= notableShare {
			vals = append(vals, "NULL "+formatShare(p.NullFraction))
			nullShown = true
		}
		head := distinctLabel(p) + ": "
		if len(p.TopValues) > maxShownValues {
			head = distinctLabel(p) + ", top: "
		}
		parts = append(parts, head+joinWithinLimit(vals, maxProfileRunes-utf8.RuneCountInString(head)))

	default:
		if p.Min != "" || p.Max != "" {
			parts = append(parts, "range "+clipRunes(oneLine(p.Min), maxValueRunes)+".."+clipRunes(oneLine(p.Max), maxValueRunes))
		}
		if len(p.TopValues) > 0 {
			ex := make([]string, 0, maxExampleValues)
			for _, v := range p.TopValues {
				if len(ex) >= maxExampleValues {
					break
				}
				if v.Value == "" {
					continue // '' is reported as a share below
				}
				ex = append(ex, formatValue(v.Value, numeric))
			}
			label := distinctLabel(p)
			if len(ex) > 0 {
				label += "; e.g. " + strings.Join(ex, ", ")
			}
			parts = append(parts, label)
		} else if p.DistinctCount > 0 && len(parts) == 0 {
			parts = append(parts, distinctLabel(p))
		}
	}

	if !nullShown && p.NullFraction >= notableShare {
		parts = append(parts, formatShare(p.NullFraction)+" null")
	}
	if !emptyShown && !p.Masked && p.EmptyFraction >= notableShare {
		parts = append(parts, formatShare(p.EmptyFraction)+" ''")
	}
	if len(parts) == 0 {
		return ""
	}
	return clipRunes(strings.Join(parts, ", "), maxProfileRunes)
}

func distinctLabel(p *db.ColumnProfile) string {
	if p.DistinctCapped {
		return formatCount(p.DistinctCount) + "+ distinct"
	}
	return formatCount(p.DistinctCount) + " distinct"
}

// tableRowCount returns the table's row count from any profiled column.
func tableRowCount(t db.TableSchema) (int64, bool) {
	for _, c := range t.Columns {
		if c.Profile != nil && c.Profile.TableRows >= 0 && c.Profile.Privacy != db.PrivacySchema {
			return c.Profile.TableRows, true
		}
	}
	return 0, false
}

func isNumericType(typ string) bool {
	t := strings.ToUpper(typ)
	for _, k := range []string{"INT", "REAL", "FLOA", "DOUB", "NUMERIC", "DECIMAL"} {
		if strings.Contains(t, k) {
			return true
		}
	}
	return false
}

// formatValue quotes text values SQL-style and leaves numbers bare, so the
// model sees the literal it would write.
func formatValue(v string, numeric bool) string {
	v = clipRunes(oneLine(v), maxValueRunes)
	if numeric {
		if _, err := strconv.ParseFloat(v, 64); err == nil {
			return v
		}
	}
	return "'" + strings.ReplaceAll(v, "'", "''") + "'"
}

// formatShare renders a fraction as a whole percent; small non-zero shares
// show as "<1%".
func formatShare(f float64) string {
	if f <= 0 {
		return "0%"
	}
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

// clipRunes shortens s to at most max runes, ending in "…" when cut.
func clipRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max-1]) + "…"
}

// joinWithinLimit joins items with ", " and stops (adding "…") before the
// result would pass max runes.
func joinWithinLimit(items []string, max int) string {
	var b strings.Builder
	n := 0
	for i, it := range items {
		add := utf8.RuneCountInString(it)
		if i > 0 {
			add += 2
		}
		if n+add > max {
			if i == 0 {
				return clipRunes(it, max)
			}
			b.WriteString(", …")
			break
		}
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(it)
		n += add
	}
	return b.String()
}
