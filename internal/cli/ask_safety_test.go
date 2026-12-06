package cli

import (
	"os"
	"testing"

	"github.com/SrabanMondal/text2sql/internal/bench"
)

func TestIsSafeQuery(t *testing.T) {
	allowed := []string{
		"SELECT 1",
		"  select name from t",
		"WITH r AS (SELECT raceId FROM races) SELECT * FROM r",
		"with recursive c(x) as (select 1 union all select x+1 from c where x < 3) select x from c",
		"(SELECT 1) UNION (SELECT 2)",
		"SELECT REPLACE(name, 'a', 'b') FROM t",
		"SELECT \"Update\" FROM t",
		"SELECT CreationDate, LastEditDate FROM posts",
	}
	for _, q := range allowed {
		if err := isSafeQuery(q); err != nil {
			t.Errorf("should allow %q: %v", q, err)
		}
	}

	blocked := []string{
		"",
		"DELETE FROM t",
		"UPDATE t SET a = 1",
		"INSERT INTO t VALUES (1)",
		"DROP TABLE t",
		"WITH x AS (SELECT 1) DELETE FROM t",
		"WITH x AS (SELECT 1) INSERT INTO t SELECT * FROM x",
		"SELECT 1; DROP TABLE t",
		"REPLACE INTO t VALUES (1)",
		"PRAGMA writable_schema = 1",
		"ATTACH DATABASE 'x.db' AS x",
	}
	for _, q := range blocked {
		if err := isSafeQuery(q); err == nil {
			t.Errorf("should block %q", q)
		}
	}
}

// Every BIRD gold query is a valid read-only query, so the safety check must
// accept all of them. Runs only when the dataset is available:
// SQLLM_BIRD_QUESTIONS=path/to/mini_dev_sqlite.jsonl go test ./internal/cli
func TestIsSafeQueryAcceptsAllBirdGoldSQL(t *testing.T) {
	path := os.Getenv("SQLLM_BIRD_QUESTIONS")
	if path == "" {
		t.Skip("set SQLLM_BIRD_QUESTIONS to run against BIRD gold SQL")
	}
	qs, err := bench.BIRD{QuestionsPath: path}.Questions()
	if err != nil {
		t.Fatal(err)
	}
	rejected := 0
	for _, q := range qs {
		if err := isSafeQuery(q.GoldSQL); err != nil {
			rejected++
			if rejected <= 10 {
				t.Errorf("q%s rejected: %v\n%s", q.ID, err, q.GoldSQL)
			}
		}
	}
	if rejected > 0 {
		t.Errorf("%d of %d gold queries rejected", rejected, len(qs))
	}
}
