package profile

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/SrabanMondal/text2sql/internal/db"
)

func silent() *slog.Logger { return slog.New(slog.DiscardHandler) }

func openTemp(t *testing.T) *sql.DB {
	t.Helper()
	conn, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "t.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func exec(t *testing.T, conn *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := conn.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// patients: 10 rows with NULLs, blanks, low-cardinality text, numbers, text
// dates, a DATE-declared column, comma-separated keywords and emails.
func patientsDB(t *testing.T) (*sql.DB, db.TableSchema) {
	conn := openTemp(t)
	exec(t, conn, `CREATE TABLE patients (
		id INTEGER PRIMARY KEY,
		sex TEXT,
		age INTEGER,
		weight REAL,
		visit TEXT,
		born DATE,
		keywords TEXT,
		contact TEXT,
		email TEXT
	)`)
	sexes := []any{"M", "F", "", "F", nil, "F", "M", "", "F", nil}
	for i := 0; i < 10; i++ {
		var age any = 20 + i
		if i == 3 {
			age = nil
		}
		exec(t, conn, fmt.Sprintf(
			"INSERT INTO patients VALUES (%d, %s, %s, %v, '2021-0%d-15', '1990-01-0%d', '%s', 'user%d@example.org', 'p%d@mail.com')",
			i+1, sqlLit(sexes[i]), sqlLit(age), 50.5+float64(i), i%9+1, i%9+1,
			[]string{"a,b", "a,c", "b"}[i%3], i, i))
	}
	tables, err := (&db.DBExtractor{DB: conn, Driver: "sqlite3", Log: silent()}).ExtractSchema()
	if err != nil || len(tables) != 1 {
		t.Fatalf("extract: %v %v", tables, err)
	}
	return conn, tables[0]
}

func sqlLit(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case string:
		return "'" + x + "'"
	default:
		return fmt.Sprint(x)
	}
}

func profileOf(t *testing.T, privacy string) map[string]*db.ColumnProfile {
	conn, ts := patientsDB(t)
	tp, err := Table(context.Background(), conn, ts, Options{Privacy: privacy})
	if err != nil {
		t.Fatal(err)
	}
	if tp.Privacy != privacy {
		t.Fatalf("privacy = %q", tp.Privacy)
	}
	return tp.Columns
}

func TestProfileSamples(t *testing.T) {
	cols := profileOf(t, db.PrivacySamples)

	sex := cols["sex"]
	if sex.SampledRows != 10 || sex.TableRows != 10 {
		t.Errorf("rows: sampled %d table %d", sex.SampledRows, sex.TableRows)
	}
	if sex.NullFraction != 0.2 || sex.EmptyFraction != 0.2 {
		t.Errorf("sex null %.2f empty %.2f", sex.NullFraction, sex.EmptyFraction)
	}
	if sex.DistinctCount != 3 || sex.DistinctCapped {
		t.Errorf("sex distinct %d capped %t", sex.DistinctCount, sex.DistinctCapped)
	}
	want := []db.ValueCount{{Value: "F", Count: 4}, {Value: "M", Count: 2}, {Value: "", Count: 2}}
	if fmt.Sprint(sex.TopValues) != fmt.Sprint(want) {
		t.Errorf("sex top = %v, want %v", sex.TopValues, want)
	}
	if sex.Masked {
		t.Error("sex should not be masked")
	}

	age := cols["age"]
	if age.Min != "20" || age.Max != "29" || age.NullFraction != 0.1 {
		t.Errorf("age min %q max %q null %.2f", age.Min, age.Max, age.NullFraction)
	}
	if w := cols["weight"]; w.Min != "50.5" || w.Max != "59.5" {
		t.Errorf("weight min %q max %q", w.Min, w.Max)
	}
	if v := cols["visit"]; v.Min != "2021-01-15" || v.Max != "2021-09-15" {
		t.Errorf("visit min %q max %q", v.Min, v.Max)
	}
	// DATE-declared column keeps its stored text, not a time.Time rendering.
	if b := cols["born"]; b.Min != "1990-01-01" || len(b.TopValues) == 0 || b.TopValues[0].Value != "1990-01-01" {
		t.Errorf("born min %q top %v", b.Min, b.TopValues)
	}
	kw := cols["keywords"]
	if len(kw.TopValues) != 3 || kw.TopValues[0].Value != "a,b" || kw.TopValues[0].Count != 4 {
		t.Errorf("keywords top = %v", kw.TopValues)
	}

	// Personal by name (email) and by value shape (contact holds emails).
	for _, name := range []string{"email", "contact"} {
		c := cols[name]
		if !c.Masked || len(c.TopValues) != 0 || c.Min != "" || c.Max != "" {
			t.Errorf("%s should be masked with no values: %+v", name, c)
		}
		if c.DistinctCount != 10 {
			t.Errorf("%s distinct = %d", name, c.DistinctCount)
		}
	}
}

// samples-unmasked is for public data: personal-looking columns keep values.
func TestProfileSamplesUnmaskedKeepsPersonalValues(t *testing.T) {
	cols := profileOf(t, db.PrivacySamplesUnmasked)
	for _, name := range []string{"email", "contact"} {
		c := cols[name]
		if c.Masked || len(c.TopValues) == 0 || c.Min == "" {
			t.Errorf("%s should keep values in samples-unmasked: %+v", name, c)
		}
	}
	if sex := cols["sex"]; len(sex.TopValues) != 3 {
		t.Errorf("sex top values lost: %v", sex.TopValues)
	}
}

func TestParsePrivacyAcceptsUnmasked(t *testing.T) {
	if m, err := db.ParsePrivacy("Samples-Unmasked"); err != nil || m != db.PrivacySamplesUnmasked {
		t.Fatalf("got %q, %v", m, err)
	}
	if _, err := db.ParsePrivacy("public"); err == nil {
		t.Fatal("unknown mode should fail")
	}
}

func TestProfileShapeHidesText(t *testing.T) {
	cols := profileOf(t, db.PrivacyShape)
	for name, c := range cols {
		if len(c.TopValues) != 0 {
			t.Errorf("%s: shape mode has top values %v", name, c.TopValues)
		}
	}
	for _, name := range []string{"sex", "keywords", "email", "contact"} {
		if c := cols[name]; c.Min != "" || c.Max != "" {
			t.Errorf("%s: shape mode shows text min/max %q %q", name, c.Min, c.Max)
		}
	}
	if c := cols["age"]; c.Min != "20" || c.Max != "29" {
		t.Errorf("age range lost in shape mode: %q %q", c.Min, c.Max)
	}
	if c := cols["visit"]; c.Min != "2021-01-15" {
		t.Errorf("date range lost in shape mode: %q", c.Min)
	}
	if c := cols["sex"]; c.EmptyFraction != 0.2 || c.DistinctCount != 3 {
		t.Errorf("shape counts: %+v", c)
	}
}

func TestProfileSchemaIsNil(t *testing.T) {
	cols := profileOf(t, db.PrivacySchema)
	for name, c := range cols {
		if c != nil {
			t.Errorf("%s: schema mode made a profile", name)
		}
	}
}

func TestProfileCapsAndCounts(t *testing.T) {
	conn := openTemp(t)
	exec(t, conn, "CREATE TABLE big (n INTEGER, note TEXT)",
		`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < 3000)
		 INSERT INTO big SELECT i, 'note number ' || i || ' ' || replace(hex(zeroblob(40)), '0', 'x') FROM c`)
	ts := db.TableSchema{TableName: "big", Columns: []db.ColumnData{{Name: "n", Type: "INTEGER"}, {Name: "note", Type: "TEXT"}}}

	tp, err := Table(context.Background(), conn, ts, Options{SampleRows: 2000, DistinctCap: 100})
	if err != nil {
		t.Fatal(err)
	}
	n := tp.Columns["n"]
	if n.SampledRows != 2000 || n.TableRows != 3000 {
		t.Errorf("sampled %d table %d", n.SampledRows, n.TableRows)
	}
	if n.DistinctCount != 100 || !n.DistinctCapped {
		t.Errorf("distinct %d capped %t", n.DistinctCount, n.DistinctCapped)
	}
	note := tp.Columns["note"]
	if r := []rune(note.TopValues[0].Value); len(r) != DefaultMaxValueLen+3 {
		t.Errorf("long value not truncated: %d runes", len(r))
	}
	if r := []rune(note.Max); len(r) != DefaultMaxValueLen+3 {
		t.Errorf("long max not truncated: %d runes", len(r))
	}
}

// One unreadable column (missing from the table) must not fail the others.
func TestProfileBadColumnDoesNotFailTable(t *testing.T) {
	conn := openTemp(t)
	exec(t, conn, "CREATE TABLE t (a INTEGER)", "INSERT INTO t VALUES (1), (2)")
	ts := db.TableSchema{TableName: "t", Columns: []db.ColumnData{{Name: "a", Type: "INTEGER"}, {Name: "ghost", Type: "TEXT"}}}
	tp, err := Table(context.Background(), conn, ts, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if tp.Columns["a"] == nil || tp.Columns["a"].Max != "2" {
		t.Errorf("a = %+v", tp.Columns["a"])
	}
	if tp.Columns["ghost"] != nil {
		t.Error("ghost column should have no profile")
	}
}

func TestPersonalName(t *testing.T) {
	for name, want := range map[string]bool{
		"email": true, "AdmEmail1": true, "phone": true, "Phone": true, "mobile_no": true,
		"first_name": true, "LastName": true, "AdmFName1": true, "full_name": true, "surname": true,
		"address": true, "MailStreet": true, "Street": true, "ssn": true, "passport_no": true,
		"national_id": true, "dob": true, "birth_date": true, "birthday": true, "date_of_birth": true,
		"ip_address": true, "IPAddress": true, "card_number": true, "iban": true, "account_number": true,
		"name": false, "player_name": false, "team_long_name": false, "account_id": false, "card_id": false,
		"address_id": false, "Phone_ID": false, "address_type_code": false, "date_address_from": false,
		"passport_id": true, "Mgr_ssn": true,
		"sex": false, "keywords": false, "date": false, "type": false, "status": false, "zip": false,
	} {
		if got := personalName(name); got != want {
			t.Errorf("personalName(%q) = %t, want %t", name, got, want)
		}
	}
}

func TestLooksPersonal(t *testing.T) {
	for v, want := range map[string]bool{
		"a.b@example.com": true, "+1 555 123 4567": true, "(555) 123-4567": true,
		"94544-1136": false, "5.0.0.419": false, "192.168.0.1": false, "2008-08-01 00:00:00": false, "1234567890": false, "12.5": false, "hello world": false, "a,b,c": false,
	} {
		if got := looksPersonal(v); got != want {
			t.Errorf("looksPersonal(%q) = %t, want %t", v, got, want)
		}
	}
}
