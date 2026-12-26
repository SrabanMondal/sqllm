package cli

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net/url"
	"strings"
	"testing"
)

func postgresOptions(t *testing.T, dsn string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query().Get("options")
}

// fakePGConn answers every query with one text value, or with err.
type fakePGConn struct {
	setting string
	err     error
	closed  *bool
}

func (c fakePGConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not used") }
func (c fakePGConn) Begin() (driver.Tx, error)           { return nil, errors.New("not used") }
func (c fakePGConn) Close() error                        { *c.closed = true; return nil }
func (c fakePGConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	if c.err != nil {
		return nil, c.err
	}
	return &fakePGRows{setting: c.setting}, nil
}

type fakePGRows struct {
	setting string
	done    bool
}

func (r *fakePGRows) Columns() []string { return []string{"setting"} }
func (r *fakePGRows) Close() error      { return nil }
func (r *fakePGRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = []byte(r.setting)
	return nil
}

type fakePGConnector struct{ conn fakePGConn }

func (c fakePGConnector) Connect(context.Context) (driver.Conn, error) { return c.conn, nil }
func (c fakePGConnector) Driver() driver.Driver                        { return nil }

// A server or proxy that ignores the read-only setting must not get queries.
func TestReadOnlyConnectorChecksTheServer(t *testing.T) {
	for _, tc := range []struct {
		name, setting string
		err           error
		wantErr       string
	}{
		{"on", "on", nil, ""},
		{"ignored by the server", "off", nil, "not read-only"},
		{"check fails", "", errors.New("boom"), "read-only check failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			closed := false
			db := sql.OpenDB(readOnlyConnector{fakePGConnector{fakePGConn{tc.setting, tc.err, &closed}}})
			defer db.Close()
			var got string
			err := db.QueryRow("SELECT 1").Scan(&got)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if !closed {
				t.Fatal("the refused connection was left open")
			}
		})
	}
}
