package cli

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestSampleBirdQuestionsIsStratifiedAndStable(t *testing.T) {
	var qs []BirdQuestion
	id := 0
	for db, n := range map[string]int{"a": 50, "b": 30, "c": 20} {
		for i := 0; i < n; i++ {
			qs = append(qs, BirdQuestion{QuestionID: id, DBID: db, Question: "q", SQL: "select 1"})
			id++
		}
	}

	s1 := SampleBirdQuestions(qs, 10, 7)
	s2 := SampleBirdQuestions(qs, 10, 7)
	if len(s1) != 10 {
		t.Fatalf("sample size = %d, want 10", len(s1))
	}
	per := map[string]int{}
	for i := range s1 {
		if s1[i] != s2[i] {
			t.Fatal("same seed should give the same sample")
		}
		per[s1[i].DBID]++
	}
	if per["a"] != 5 || per["b"] != 3 || per["c"] != 2 {
		t.Fatalf("per-database counts = %v, want a=5 b=3 c=2", per)
	}
}

// Column names, row order and duplicates must not matter (BIRD's set
// comparison); different values must.
func TestRowSetComparisonMatchesBirdSemantics(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range []string{
		"CREATE TABLE t (id INTEGER, name TEXT)",
		"INSERT INTO t VALUES (1,'x'),(2,'y'),(2,'y')",
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}

	gold, err := queryRowSet(db, "SELECT id, name FROM t ORDER BY id", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	same, err := queryRowSet(db, "SELECT DISTINCT id AS a, name AS b FROM t ORDER BY id DESC", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !sameRowSet(gold, same) {
		t.Fatal("aliases, order and duplicates should not change the result set")
	}
	diff, err := queryRowSet(db, "SELECT id, name FROM t WHERE id = 1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if sameRowSet(gold, diff) {
		t.Fatal("different rows must not match")
	}
}

func TestProviderErrorsAreNotScoredAsWrong(t *testing.T) {
	if !isProviderError(errors.New("ask reasoning failed at iteration 1: LLM request failed after 4 retries: LLM API request failed: HTTP 429: rate")) {
		t.Fatal("rate-limit failure should be classed as a provider error")
	}
	if isProviderError(errors.New("LLM failed to produce SQL within 5 iterations")) {
		t.Fatal("model failing to answer is a wrong answer, not a provider error")
	}
}

func TestBirdPromptEvidence(t *testing.T) {
	q := BirdQuestion{Question: "How many?", Evidence: "rate = a / b"}
	if got := birdPrompt(q, false); got != "How many?" {
		t.Fatalf("without evidence got %q", got)
	}
	if got := birdPrompt(q, true); got == "How many?" {
		t.Fatal("evidence should be appended when on")
	}
}
