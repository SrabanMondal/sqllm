package cli

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/lib/pq"
)

// openReadOnlyTarget opens the user's target database so that generated SQL
// cannot change it, as a second line of defence behind isSafeQuery.
//
//   - SQLite: a file: URI with mode=ro; the engine refuses every write.
//   - PostgreSQL: every connection of the pool starts with
//     default_transaction_read_only=on, so each statement runs in a read-only
//     transaction and INSERT/UPDATE/DELETE/DDL fail with "cannot execute ...
//     in a read-only transaction". Each new connection is asked whether the
//     setting took effect and is refused if not (readOnlyConnector).
func openReadOnlyTarget(dbType, databaseURL string) (*sql.DB, error) {
	if dbType == "postgres" {
		dsn, err := readOnlyPostgresDSN(databaseURL)
		if err != nil {
			return nil, err
		}
		connector, err := pq.NewConnector(dsn)
		if err != nil {
			return nil, fmt.Errorf("failed to open target database: %w", err)
		}
		return sql.OpenDB(readOnlyConnector{connector}), nil
	}
	dsn, err := readOnlySQLiteDSN(databaseURL)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite3", dsn)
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

// readOnlyPostgresDSN sets default_transaction_read_only=on in a postgres://
// URL through the options start-up parameter, after any options already there
// (the last setting wins). Sent as a start-up parameter of its own it is
// dropped without an error by proxies such as Neon's.
func readOnlyPostgresDSN(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("invalid PostgreSQL URL: %w", err)
	}
	q := u.Query()
	q.Del("default_transaction_read_only")
	q.Set("options", strings.TrimSpace(q.Get("options")+" -c default_transaction_read_only=on"))
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// readOnlyConnector refuses a new PostgreSQL connection unless the server
// says its transactions are read-only. A proxy between sqllm and the server
// can drop the setting without an error.
type readOnlyConnector struct{ driver.Connector }

func (c readOnlyConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkReadOnlyConn(ctx, conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func checkReadOnlyConn(ctx context.Context, conn driver.Conn) error {
	queryer, ok := conn.(driver.QueryerContext)
	if !ok {
		return fmt.Errorf("target database: cannot check that the connection is read-only")
	}
	rows, err := queryer.QueryContext(ctx, "SHOW default_transaction_read_only", nil)
	if err != nil {
		return fmt.Errorf("target database: read-only check failed: %w", err)
	}
	defer rows.Close()
	row := make([]driver.Value, 1)
	if err := rows.Next(row); err != nil {
		return fmt.Errorf("target database: read-only check failed: %w", err)
	}
	var setting string
	switch v := row[0].(type) {
	case string:
		setting = v
	case []byte:
		setting = string(v)
	}
	if setting != "on" {
		return fmt.Errorf("target database: refused, the connection is not read-only (default_transaction_read_only is %q)", setting)
	}
	return nil
}
