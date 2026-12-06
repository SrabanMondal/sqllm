// Package profile computes column profiles (db.ColumnProfile) from a bounded
// sample of a table's rows, so prompts can show what the data really looks
// like: blank values, value formats, ranges and frequent values.
//
// Sampling rules:
//   - One query per table reads at most Options.SampleRows rows with a plain
//     LIMIT (no ORDER BY, so it is cheap and deterministic for an unchanged
//     table). If that query fails, each column is read on its own, so one bad
//     column cannot fail the table.
//   - TableRows: when the sample is smaller than the limit it is the exact
//     row count for free. Otherwise COUNT(*) runs with Options.CountTimeout;
//     if it does not finish in time (or fails) TableRows is -1.
//
// Privacy rules (see db.PrivacySamples etc.):
//   - samples: counts, ranges and top values; personal-looking columns are
//     Masked (no TopValues, no Min/Max).
//   - shape: counts, plus Min/Max for numeric and ISO date columns only; never
//     TopValues or text values. Personal-looking columns also lose Min/Max.
//   - schema: no profile at all (nil).
package profile

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/SrabanMondal/text2sql/internal/db"
)

// Options tunes profiling. Zero values take the defaults below.
type Options struct {
	Privacy      string        // db.PrivacySamples (default), PrivacyShape or PrivacySchema
	Driver       string        // "sqlite3" (default) or "postgres"
	SampleRows   int           // rows read per table (default 20,000)
	DistinctCap  int           // distinct values counted per column (default 1,000)
	TopK         int           // frequent values kept (default 5)
	MaxValueLen  int           // runes kept of a stored value (default 60)
	QueryTimeout time.Duration // per sample query (default 60s)
	CountTimeout time.Duration // per COUNT(*) (default 2s)
	Log          *slog.Logger
}

const (
	DefaultSampleRows   = 20000
	DefaultDistinctCap  = 1000
	DefaultTopK         = 5
	DefaultMaxValueLen  = 60
	DefaultQueryTimeout = 60 * time.Second
	DefaultCountTimeout = 2 * time.Second
)

func (o Options) withDefaults() (Options, error) {
	p, err := db.ParsePrivacy(o.Privacy)
	if err != nil {
		return o, err
	}
	o.Privacy = p
	if o.Driver == "" {
		o.Driver = "sqlite3"
	}
	if o.SampleRows <= 0 {
		o.SampleRows = DefaultSampleRows
	}
	if o.DistinctCap <= 0 {
		o.DistinctCap = DefaultDistinctCap
	}
	if o.TopK <= 0 {
		o.TopK = DefaultTopK
	}
	if o.MaxValueLen <= 0 {
		o.MaxValueLen = DefaultMaxValueLen
	}
	if o.QueryTimeout <= 0 {
		o.QueryTimeout = DefaultQueryTimeout
	}
	if o.CountTimeout <= 0 {
		o.CountTimeout = DefaultCountTimeout
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return o, nil
}

func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// selectExpr reads a column's stored value as is. In SQLite the unary + makes
// it an expression without a declared type, so the driver does not turn DATE
// or BOOLEAN columns into time.Time/bool: we see the text that is stored.
func (o Options) selectExpr(col string) string {
	if o.Driver == "sqlite3" {
		return "+" + quoteIdent(col)
	}
	return quoteIdent(col)
}

// Table profiles one table. In schema mode it returns profiles with every
// column nil. A returned error means no column could be read at all.
func Table(ctx context.Context, conn *sql.DB, t db.TableSchema, opt Options) (db.TableProfiles, error) {
	opt, err := opt.withDefaults()
	out := db.TableProfiles{Table: t.TableName, Privacy: opt.Privacy, Columns: map[string]*db.ColumnProfile{}}
	if err != nil {
		return out, err
	}
	if opt.Privacy == db.PrivacySchema || len(t.Columns) == 0 {
		return out, nil
	}

	accs := make([]*accumulator, len(t.Columns))
	for i, c := range t.Columns {
		accs[i] = newAccumulator(c, opt)
	}

	sampled, partial, err := sampleAll(ctx, conn, t, accs, opt)
	failed := make([]bool, len(accs))
	if err != nil {
		// Fall back to one query per column.
		opt.Log.Debug("table sample failed, reading columns one by one", "table", t.TableName, "err", err)
		sampled, partial = 0, false
		okAny := false
		for i, c := range t.Columns {
			accs[i] = newAccumulator(c, opt)
			n, p, cerr := sampleColumn(ctx, conn, t.TableName, accs[i], opt)
			if cerr != nil {
				opt.Log.Debug("column sample failed", "table", t.TableName, "column", c.Name, "err", cerr)
				failed[i] = true
				continue
			}
			okAny = true
			partial = partial || p
			sampled = max(sampled, n)
		}
		if !okAny {
			return out, fmt.Errorf("profile %s: %w", t.TableName, err)
		}
	}

	// Fewer rows than the limit, read to the end: that is the exact count.
	var tableRows int64
	if sampled < int64(opt.SampleRows) && !partial {
		tableRows = sampled
	} else {
		tableRows = countRows(ctx, conn, t.TableName, opt)
	}

	for i, c := range t.Columns {
		if failed[i] {
			continue
		}
		out.Columns[c.Name] = accs[i].finish(tableRows)
	}
	return out, nil
}

// Tables profiles many tables one after another. A table that fails is logged
// and left out of the result (so it is tried again next time). progress, when
// set, is called after each table.
func Tables(ctx context.Context, conn *sql.DB, tables []db.TableSchema, opt Options, progress func(done, total int)) ([]db.TableProfiles, error) {
	opt, err := opt.withDefaults()
	if err != nil {
		return nil, err
	}
	out := make([]db.TableProfiles, 0, len(tables))
	for i, t := range tables {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		tp, err := Table(ctx, conn, t, opt)
		if err != nil {
			opt.Log.Warn("could not profile table", "table", t.TableName, "err", err)
		} else {
			out = append(out, tp)
		}
		if progress != nil {
			progress(i+1, len(tables))
		}
	}
	return out, nil
}

func sampleAll(ctx context.Context, conn *sql.DB, t db.TableSchema, accs []*accumulator, opt Options) (int64, bool, error) {
	exprs := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		exprs[i] = opt.selectExpr(c.Name)
	}
	q := fmt.Sprintf("SELECT %s FROM %s LIMIT %d", strings.Join(exprs, ", "), quoteIdent(t.TableName), opt.SampleRows)
	return runSample(ctx, conn, q, accs, opt)
}

func sampleColumn(ctx context.Context, conn *sql.DB, table string, acc *accumulator, opt Options) (int64, bool, error) {
	q := fmt.Sprintf("SELECT %s FROM %s LIMIT %d", opt.selectExpr(acc.col.Name), quoteIdent(table), opt.SampleRows)
	return runSample(ctx, conn, q, []*accumulator{acc}, opt)
}

// runSample feeds the query's rows to accs. partial is true when the query
// timed out after some rows: those rows are kept as a smaller sample.
func runSample(ctx context.Context, conn *sql.DB, q string, accs []*accumulator, opt Options) (n int64, partial bool, err error) {
	qctx, cancel := context.WithTimeout(ctx, opt.QueryTimeout)
	defer cancel()
	rows, err := conn.QueryContext(qctx, q)
	if err != nil {
		return 0, false, err
	}
	defer rows.Close()

	vals := make([]any, len(accs))
	ptrs := make([]any, len(accs))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return n, false, err
		}
		for i, a := range accs {
			a.add(vals[i])
		}
		n++
	}
	if err := rows.Err(); err != nil {
		// A timeout part-way keeps what was read: the sample is just smaller.
		if n > 0 && (errors.Is(err, context.DeadlineExceeded) || qctx.Err() != nil) {
			return n, true, nil
		}
		return n, false, err
	}
	return n, false, nil
}

func countRows(ctx context.Context, conn *sql.DB, table string, opt Options) int64 {
	cctx, cancel := context.WithTimeout(ctx, opt.CountTimeout)
	defer cancel()
	var n int64
	if err := conn.QueryRowContext(cctx, "SELECT COUNT(*) FROM "+quoteIdent(table)).Scan(&n); err != nil {
		return -1
	}
	return n
}
