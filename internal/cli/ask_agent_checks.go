package cli

import (
	"database/sql"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/SrabanMondal/text2sql/internal/db"
)

// Result checks on submit_sql (PLAN.md item 3): a query that runs cleanly
// but gives an empty result, a NULL or blank group, or an all-NULL column
// gets one feedback message instead of being accepted, at most
// agentCheckMaxRounds times per question.
const (
	agentCheckRowCap    = 1000 // rows read for checking
	agentCheckMaxRounds = 2

	checkEmpty         = "empty"
	checkNullGroup     = "null_group"
	checkAllNullColumn = "all_null_column"
	checkSingleNull    = "single_null"

	// Record entries after the fired checks: did the accepted SQL differ
	// from the flagged one?
	checkChanged   = "changed"
	checkUnchanged = "unchanged"
)

// resultChecks is one question's check state.
type resultChecks struct {
	rounds  int
	flagged map[string]bool // normalised SQL that got feedback
	last    string          // normalised SQL of the latest feedback
	fired   []string        // check names, in order
}

func newResultChecks() *resultChecks {
	return &resultChecks{flagged: map[string]bool{}}
}

// record lists the checks that fired and whether the final SQL changed after
// feedback; nil when no check fired.
func (c *resultChecks) record(finalSQL string) []string {
	if c == nil || len(c.fired) == 0 {
		return nil
	}
	out := append([]string(nil), c.fired...)
	if normalizeSQLForCompare(finalSQL) == c.last {
		return append(out, checkUnchanged)
	}
	return append(out, checkChanged)
}

// checking reports whether the next submit_sql result is inspected.
func (e *agentEnv) checking() bool {
	return e.checks != nil && e.checksOn && e.checks.rounds < agentCheckMaxRounds
}

// resultStats is what the checks need from a result: per column, how many
// rows are NULL or blank and whether any value looks like a label.
type resultStats struct {
	cols    []string
	rows    int
	capped  bool
	blank   []int
	label   []bool
	grouped bool
}

func scanResultStats(rows *sql.Rows, cols []string) (resultStats, error) {
	s := resultStats{cols: cols, blank: make([]int, len(cols)), label: make([]bool, len(cols))}
	for rows.Next() {
		if s.rows >= agentCheckRowCap {
			s.capped = true
			break
		}
		vals, err := scanRow(rows, len(cols))
		if err != nil {
			return s, err
		}
		for i, v := range vals {
			blank, label := classifyValue(v)
			if blank {
				s.blank[i]++
			}
			if label {
				s.label[i] = true
			}
		}
		s.rows++
	}
	return s, rows.Err()
}

// classifyValue says whether v is NULL or blank text, and whether it is a
// non-numeric (label-like) value.
func classifyValue(v any) (blank, label bool) {
	var text string
	switch x := v.(type) {
	case nil:
		return true, false
	case []byte:
		text = string(x)
	case string:
		text = x
	case time.Time:
		return false, true
	default:
		return false, false // numbers and booleans
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return true, false
	}
	if _, err := strconv.ParseFloat(text, 64); err == nil {
		return false, false
	}
	return false, true
}

var groupByRe = regexp.MustCompile(`(?i)\bgroup\s+by\b`)

// resultIssue is one fired check with its feedback sentence.
type resultIssue struct {
	name     string
	sentence string
	summary  string
}

// issues runs the checks. privacy decides how much the sentences say: no
// mode shows values; schema mode also leaves out per-column NULL counts.
func (s resultStats) issues(privacy string) []resultIssue {
	if s.rows == 0 {
		return []resultIssue{{checkEmpty,
			"The result has 0 rows. Check filters and value spellings with sample_values.",
			"0 rows"}}
	}
	if s.rows == 1 && len(s.cols) == 1 && s.blank[0] == 1 {
		return []resultIssue{{checkSingleNull,
			"The result is a single NULL or blank value. Check filters, joins and value spellings.",
			"single NULL"}}
	}
	var out []resultIssue
	var allNull []string
	for i, c := range s.cols {
		if s.blank[i] == s.rows {
			allNull = append(allNull, c)
		}
	}
	if len(allNull) > 0 {
		what := "Column " + allNull[0] + " is"
		if len(allNull) > 1 {
			what = "Columns " + strings.Join(allNull, ", ") + " are"
		}
		out = append(out, resultIssue{checkAllNullColumn,
			what + " NULL or blank in every row. Check that it comes from the right table and join.",
			"all-NULL column"})
	}
	// Only GROUP BY results: a plain list may legitimately hold NULL labels
	// that the expected answer keeps.
	if s.grouped && s.rows > 1 {
		for i, c := range s.cols {
			if !s.label[i] || s.blank[i] == 0 || s.blank[i] == s.rows {
				continue
			}
			where := "some rows"
			if privacy != db.PrivacySchema {
				of := fmt.Sprint(s.rows)
				if s.capped {
					of = fmt.Sprintf("the first %d", s.rows)
				}
				where = fmt.Sprintf("%d of %s rows", s.blank[i], of)
			}
			out = append(out, resultIssue{checkNullGroup,
				fmt.Sprintf("Column %s is NULL or blank in %s, so the result has a NULL or blank group. Check joins and filters, or leave NULLs out if the question wants real values.", c, where),
				"NULL group"})
			break
		}
	}
	return out
}

// checkFeedback is the tool result for a submission that tripped checks.
func checkFeedback(issues []resultIssue) toolOutcome {
	var b strings.Builder
	b.WriteString("Not accepted yet. Result check: ")
	sums := make([]string, 0, len(issues))
	for i, is := range issues {
		if i > 0 {
			b.WriteString(" ")
		}
		b.WriteString(is.sentence)
		sums = append(sums, is.summary)
	}
	b.WriteString(" Fix the query and call submit_sql again, or call submit_sql with the same query unchanged if this result is correct.")
	return toolOutcome{Content: b.String(), Summary: strings.Join(sums, ", ") + ": asked to re-check"}
}

// normalizeSQLForCompare makes two submissions of the same query equal:
// whitespace collapsed, trailing semicolons dropped, and letter case folded
// outside single-quoted literals.
func normalizeSQLForCompare(q string) string {
	q = strings.TrimSpace(q)
	for strings.HasSuffix(q, ";") {
		q = strings.TrimSpace(strings.TrimSuffix(q, ";"))
	}
	var b strings.Builder
	inLit, space := false, false
	for _, r := range q {
		if inLit {
			b.WriteRune(r)
			if r == '\'' {
				inLit = false
			}
			continue
		}
		switch {
		case r == '\'':
			if space {
				b.WriteByte(' ')
				space = false
			}
			inLit = true
			b.WriteRune(r)
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			space = b.Len() > 0
		default:
			if space {
				b.WriteByte(' ')
				space = false
			}
			b.WriteString(strings.ToLower(string(r)))
		}
	}
	return b.String()
}
