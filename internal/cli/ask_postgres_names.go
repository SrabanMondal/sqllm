package cli

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/db"
)

// PostgreSQL lower-cases names written without double quotes, so a column
// named AvgScrRead is found only as "AvgScrRead". Everything the model reads
// (schema, tool results, errors) therefore shows a name the way it must be
// written in SQL.

var plainPostgresName = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// reservedPostgresNames are the reserved words likely to be table or column
// names; they need quotes even in lower case.
var reservedPostgresNames = map[string]bool{
	"all": true, "analyse": true, "analyze": true, "and": true, "any": true, "array": true, "as": true, "asc": true,
	"asymmetric": true, "both": true, "case": true, "cast": true, "check": true, "collate": true, "column": true,
	"constraint": true, "create": true, "current_date": true, "current_role": true, "current_time": true,
	"current_timestamp": true, "current_user": true, "default": true, "deferrable": true, "desc": true,
	"distinct": true, "do": true, "else": true, "end": true, "except": true, "false": true, "fetch": true, "for": true,
	"foreign": true, "from": true, "grant": true, "group": true, "having": true, "in": true, "initially": true,
	"intersect": true, "into": true, "lateral": true, "leading": true, "limit": true, "localtime": true,
	"localtimestamp": true, "not": true, "null": true, "offset": true, "on": true, "only": true, "or": true,
	"order": true, "placing": true, "primary": true, "references": true, "returning": true, "select": true,
	"session_user": true, "some": true, "symmetric": true, "system_user": true, "table": true, "then": true,
	"to": true, "trailing": true, "true": true, "union": true, "unique": true, "user": true, "using": true,
	"variadic": true, "when": true, "where": true, "window": true, "with": true,
}

// sqlName is name as it must be written in a query: quoted for PostgreSQL
// when it needs quotes, unchanged for SQLite.
func sqlName(dbType, name string) string {
	if dbType != "postgres" || (plainPostgresName.MatchString(name) && !reservedPostgresNames[name]) {
		return name
	}
	return quoteIdent(name)
}

// postgresRules go in the agent prompts: ways PostgreSQL differs from the SQLite
// habits of the models.
const postgresRules = `
- Write table and column names exactly as the schema shows them. A name shown in double quotes needs them in the query too: PostgreSQL lower-cases names without quotes.
- PostgreSQL sorts NULL first in ORDER BY ... DESC: write DESC NULLS LAST for "highest" or "most".`

var missingNameRe = regexp.MustCompile(`(?:column|relation) "?([^"]+?)"? does not exist`)

// queryErrorText is a database error for the model. For a PostgreSQL "does
// not exist" error it adds the right spelling when only the quotes or the
// letter case were wrong.
func queryErrorText(dbType string, tables []db.TableSchema, err error) string {
	msg := err.Error()
	if dbType != "postgres" {
		return msg
	}
	m := missingNameRe.FindStringSubmatch(msg)
	if m == nil {
		return msg
	}
	missing := m[1][strings.LastIndex(m[1], ".")+1:]
	var names []string
	seen := map[string]bool{}
	add := func(name string) {
		if q := sqlName(dbType, name); strings.EqualFold(name, missing) && name != missing && !seen[q] {
			seen[q] = true
			names = append(names, q)
		}
	}
	for _, t := range tables {
		add(t.TableName)
		for _, c := range t.Columns {
			add(c.Name)
		}
	}
	if len(names) == 0 {
		return msg
	}
	return fmt.Sprintf("%s. PostgreSQL lower-cases names without double quotes: write %s, and quote every other name the schema shows in quotes",
		msg, strings.Join(names, " or "))
}
