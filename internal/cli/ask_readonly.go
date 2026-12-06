package cli

import (
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

// openReadOnlyTarget opens the user's target database so that generated SQL
// cannot change it, as a second line of defence behind isSafeQuery.
//
//   - SQLite: a file: URI with mode=ro; the engine refuses every write.
//   - PostgreSQL: default_transaction_read_only=on is sent as a start-up
//     parameter on every connection of the pool, so each statement runs in a
//     read-only transaction and INSERT/UPDATE/DELETE/DDL fail with
//     "cannot execute ... in a read-only transaction".
func openReadOnlyTarget(dbType, databaseURL string) (*sql.DB, error) {
	driver := "sqlite3"
	var dsn string
	var err error
	if dbType == "postgres" {
		driver = "postgres"
		dsn, err = readOnlyPostgresDSN(databaseURL)
	} else {
		dsn, err = readOnlySQLiteDSN(databaseURL)
	}
	if err != nil {
		return nil, err
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open target database: %w", err)
	}
	return db, nil
}

// readOnlySQLiteDSN turns a SQLite path or file: URI into a file: URI that
// opens the database read-only. An existing mode parameter is replaced.
func readOnlySQLiteDSN(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("target database path is empty")
	}
	if len(raw) >= 5 && strings.EqualFold(raw[:5], "file:") {
		path, query, _ := strings.Cut(raw[5:], "?")
		params, err := url.ParseQuery(query)
		if err != nil {
			return "", fmt.Errorf("invalid SQLite URI %q: %w", raw, err)
		}
		params.Set("mode", "ro")
		return "file:" + path + "?" + params.Encode(), nil
	}
	return "file:" + escapeSQLitePath(filepath.ToSlash(raw)) + "?mode=ro", nil
}

// escapeSQLitePath escapes the characters that would otherwise end or change
// the path part of a file: URI.
func escapeSQLitePath(p string) string {
	return strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23").Replace(p)
}

// readOnlyPostgresDSN adds default_transaction_read_only=on to a postgres://
// URL (lib/pq passes unknown parameters to the server as start-up settings).
func readOnlyPostgresDSN(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("invalid PostgreSQL URL: %w", err)
	}
	q := u.Query()
	q.Set("default_transaction_read_only", "on")
	u.RawQuery = q.Encode()
	return u.String(), nil
}
