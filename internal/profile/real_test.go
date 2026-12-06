package profile

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SrabanMondal/text2sql/internal/db"
)

// TestProfileRealDatabase times profiling of real SQLite files, opened
// read-only. Skipped unless SQLLM_PROFILE_DBS lists paths (separated by ';').
//
//	$env:SQLLM_PROFILE_DBS = 'G:\...\formula_1.sqlite;G:\...\european_football_2.sqlite'
//	go test -count=1 -run TestProfileRealDatabase -v ./internal/profile/
func TestProfileRealDatabase(t *testing.T) {
	list := os.Getenv("SQLLM_PROFILE_DBS")
	if list == "" {
		t.Skip("set SQLLM_PROFILE_DBS to time profiling of real databases")
	}
	for _, path := range strings.Split(list, ";") {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		conn, err := sql.Open("sqlite3", "file:"+filepath.ToSlash(path)+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		tables, err := (&db.DBExtractor{DB: conn, Driver: "sqlite3", Log: silent()}).ExtractSchema()
		if err != nil {
			t.Fatal(err)
		}
		extract := time.Since(start)
		for _, privacy := range []string{db.PrivacySamples, db.PrivacyShape} {
			start = time.Now()
			out, err := Tables(context.Background(), conn, tables, Options{Privacy: privacy}, nil)
			if err != nil {
				t.Fatal(err)
			}
			total := time.Since(start)
			cols, masked, slowest, slowName := 0, 0, time.Duration(0), ""
			maskedNames := map[string]int{}
			for _, tp := range out {
				for name, c := range tp.Columns {
					cols++
					if c != nil && c.Masked {
						masked++
						key := name
						if !personalName(name) {
							key += " (by value)"
						}
						maskedNames[key]++
					}
				}
			}
			if privacy == db.PrivacySamples {
				t.Logf("masked column names: %v", maskedNames)
			}
			// Slowest single table, measured again on its own.
			if privacy == db.PrivacySamples {
				for _, ts := range tables {
					s := time.Now()
					_, _ = Table(context.Background(), conn, ts, Options{Privacy: privacy})
					if d := time.Since(s); d > slowest {
						slowest, slowName = d, ts.TableName
					}
				}
			}
			t.Logf("%s [%s]: %d tables, %d columns (%d masked) profiled in %s (extract %s; slowest table %s %s)",
				filepath.Base(path), privacy, len(out), cols, masked, total.Round(time.Millisecond),
				extract.Round(time.Millisecond), slowName, slowest.Round(time.Millisecond))
		}
		_ = conn.Close()
	}
}
