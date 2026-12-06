package profile

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/SrabanMondal/text2sql/internal/db"
)

// shapeCheckLimit is how many non-empty text values are tested against the
// email/phone/IP shapes.
const shapeCheckLimit = 200

type accumulator struct {
	col  db.ColumnData
	opt  Options
	nums bool // declared type is numeric

	rows, nulls, empties int64

	counts map[string]int64 // distinct values (capped) and how often seen
	order  []string         // first-seen order, for stable ties
	capped bool

	// Kinds of the non-NULL, non-blank values seen.
	numCount, dateCount, textCount, blobCount int64
	numMin, numMax                            float64
	numMinS, numMaxS                          string
	strMin, strMax                            string
	haveStr                                   bool

	shapeChecked, shapePersonal int
}

func newAccumulator(c db.ColumnData, opt Options) *accumulator {
	return &accumulator{col: c, opt: opt, nums: isNumericType(c.Type), counts: map[string]int64{}}
}

func isNumericType(t string) bool {
	t = strings.ToUpper(t)
	for _, k := range []string{"INT", "REAL", "FLOA", "DOUB", "NUMERIC", "DECIMAL", "NUMBER"} {
		if strings.Contains(t, k) {
			return true
		}
	}
	return false
}

func isBlobType(t string) bool {
	t = strings.ToUpper(t)
	return strings.Contains(t, "BLOB") || strings.Contains(t, "BYTEA") || strings.Contains(t, "BINARY")
}

func (a *accumulator) add(v any) {
	a.rows++
	switch x := v.(type) {
	case nil:
		a.nulls++
	case int64:
		a.addNum(float64(x), strconv.FormatInt(x, 10))
	case int:
		a.addNum(float64(x), strconv.Itoa(x))
	case int32:
		a.addNum(float64(x), strconv.FormatInt(int64(x), 10))
	case float64:
		a.addNum(x, strconv.FormatFloat(x, 'g', -1, 64))
	case float32:
		a.addNum(float64(x), strconv.FormatFloat(float64(x), 'g', -1, 32))
	case bool:
		a.addText(strconv.FormatBool(x))
	case time.Time:
		a.addDate(formatTime(x))
	case []byte:
		if isBlobType(a.col.Type) || !utf8.Valid(x) {
			a.blobCount++
			a.countDistinct("\x00blob:" + string(x[:min(len(x), 64)]))
			return
		}
		a.addString(string(x))
	case string:
		a.addString(x)
	default:
		a.addText(strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(toString(x), "\n", " "), "\r", " ")))
	}
}

func toString(v any) string {
	if s, ok := v.(interface{ String() string }); ok {
		return s.String()
	}
	return ""
}

func formatTime(t time.Time) string {
	if t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0 {
		return t.Format("2006-01-02")
	}
	return t.Format("2006-01-02 15:04:05")
}

// addString routes a text value: blank, number (only when the column is
// declared numeric, e.g. PostgreSQL numeric arrives as text), ISO date, text.
func (a *accumulator) addString(s string) {
	if strings.TrimSpace(s) == "" {
		a.empties++
		a.countDistinct(s)
		return
	}
	if a.nums {
		if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			a.addNum(f, strings.TrimSpace(s))
			return
		}
	}
	if isISODate(s) {
		a.addDate(s)
		return
	}
	a.addText(s)
}

func (a *accumulator) addNum(f float64, s string) {
	if a.numCount == 0 || f < a.numMin {
		a.numMin, a.numMinS = f, s
	}
	if a.numCount == 0 || f > a.numMax {
		a.numMax, a.numMaxS = f, s
	}
	a.numCount++
	a.addStrRange(s)
	a.countDistinct(s)
}

func (a *accumulator) addDate(s string) {
	a.dateCount++
	a.addStrRange(s)
	a.countDistinct(s)
}

func (a *accumulator) addText(s string) {
	a.textCount++
	a.addStrRange(s)
	if a.shapeChecked < shapeCheckLimit {
		a.shapeChecked++
		if looksPersonal(s) {
			a.shapePersonal++
		}
	}
	a.countDistinct(s)
}

func (a *accumulator) addStrRange(s string) {
	if !a.haveStr || s < a.strMin {
		a.strMin = s
	}
	if !a.haveStr || s > a.strMax {
		a.strMax = s
	}
	a.haveStr = true
}

func (a *accumulator) countDistinct(s string) {
	if c, ok := a.counts[s]; ok {
		a.counts[s] = c + 1
		return
	}
	if len(a.counts) >= a.opt.DistinctCap {
		a.capped = true
		return
	}
	a.counts[s] = 1
	a.order = append(a.order, s)
}

func (a *accumulator) finish(tableRows int64) *db.ColumnProfile {
	p := &db.ColumnProfile{
		Privacy:        a.opt.Privacy,
		SampledRows:    a.rows,
		TableRows:      tableRows,
		DistinctCount:  int64(len(a.counts)),
		DistinctCapped: a.capped,
	}
	if a.rows > 0 {
		p.NullFraction = float64(a.nulls) / float64(a.rows)
		p.EmptyFraction = float64(a.empties) / float64(a.rows)
	}

	masked := a.opt.Privacy != db.PrivacySamplesUnmasked &&
		(personalName(a.col.Name) || (a.shapeChecked >= 3 && a.shapePersonal*2 >= a.shapeChecked))
	p.Masked = masked

	numeric := a.numCount > 0 && a.dateCount == 0 && a.textCount == 0 && a.blobCount == 0
	dateLike := a.dateCount > 0 && a.numCount == 0 && a.textCount == 0 && a.blobCount == 0
	textual := a.textCount > 0 || (a.numCount > 0 && a.dateCount > 0)

	if !masked {
		switch {
		case numeric:
			p.Min, p.Max = a.numMinS, a.numMaxS
		case dateLike:
			p.Min, p.Max = a.strMin, a.strMax
		case textual && db.ShowsValues(a.opt.Privacy):
			p.Min, p.Max = a.short(a.strMin), a.short(a.strMax)
		}
	}

	if db.ShowsValues(a.opt.Privacy) && !masked {
		p.TopValues = a.top()
	}
	return p
}

func (a *accumulator) short(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= a.opt.MaxValueLen {
		return s
	}
	r := []rune(s)
	return string(r[:a.opt.MaxValueLen]) + "..."
}

func (a *accumulator) top() []db.ValueCount {
	if len(a.counts) == 0 {
		return nil
	}
	idx := make(map[string]int, len(a.order))
	for i, s := range a.order {
		idx[s] = i
	}
	keys := slices.Clone(a.order)
	slices.SortStableFunc(keys, func(x, y string) int {
		if c := cmp.Compare(a.counts[y], a.counts[x]); c != 0 {
			return c
		}
		return cmp.Compare(idx[x], idx[y])
	})
	var out []db.ValueCount
	for _, k := range keys {
		if len(out) >= a.opt.TopK {
			break
		}
		if strings.HasPrefix(k, "\x00blob:") {
			continue
		}
		v := k
		if strings.TrimSpace(v) != "" {
			v = a.short(v)
		}
		out = append(out, db.ValueCount{Value: v, Count: a.counts[k]})
	}
	return out
}
