package bench

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"testing"
)

func TestSampleIsStratifiedAndStable(t *testing.T) {
	var qs []Question
	id := 0
	for db, n := range map[string]int{"a": 50, "b": 30, "c": 20} {
		for i := 0; i < n; i++ {
			qs = append(qs, Question{ID: strconv.Itoa(id), DBID: db, Text: "q", GoldSQL: "select 1"})
			id++
		}
	}

	s1 := Sample(qs, 10, 7)
	s2 := Sample(qs, 10, 7)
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
	if !sort.SliceIsSorted(s1, func(i, j int) bool {
		if s1[i].DBID != s1[j].DBID {
			return s1[i].DBID < s1[j].DBID
		}
		return idLess(s1[i].ID, s1[j].ID)
	}) {
		t.Fatal("sample should be sorted by database, then id")
	}
}

// Largest remainder: 3 databases of 1 question each, n=2, gets 2 different
// databases; n >= len returns everything sorted.
func TestSampleRemainderAndAll(t *testing.T) {
	qs := []Question{{ID: "10", DBID: "b"}, {ID: "9", DBID: "b"}, {ID: "1", DBID: "a"}, {ID: "2", DBID: "c"}}
	if got := Sample(qs, 3, 1); len(got) != 3 {
		t.Fatalf("got %d questions, want 3", len(got))
	}
	all := Sample(qs, 0, 1)
	var ids []string
	for _, q := range all {
		ids = append(ids, q.ID)
	}
	if want := []string{"1", "9", "10", "2"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("all = %v, want %v (numeric id order within a database)", ids, want)
	}
}

func TestSortQuestionsNumericThenText(t *testing.T) {
	qs := []Question{{ID: "dev10", DBID: "x"}, {ID: "10", DBID: "x"}, {ID: "dev2", DBID: "x"}, {ID: "9", DBID: "x"}}
	SortQuestions(qs)
	var ids []string
	for _, q := range qs {
		ids = append(ids, q.ID)
	}
	if want := []string{"9", "10", "dev10", "dev2"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("got %v, want %v", ids, want)
	}
}

// The sample bird-eval has used for every reported result. Runs only when the
// dataset is available:
// SQLLM_BIRD_QUESTIONS=path/to/mini_dev_sqlite.jsonl go test ./internal/bench
func TestBirdSample60Seed42IsUnchanged(t *testing.T) {
	path := os.Getenv("SQLLM_BIRD_QUESTIONS")
	if path == "" {
		t.Skip("set SQLLM_BIRD_QUESTIONS to check the fixed BIRD sample")
	}
	qs, err := BIRD{QuestionsPath: path, DBRoot: filepath.Dir(path)}.Questions()
	if err != nil {
		t.Fatal(err)
	}
	want := []int{0, 19, 26, 31, 38, 39, 57, 62, 65, 72, 84, 104, 107, 108, 123, 131, 133, 147, 149, 151,
		163, 171, 184, 190, 207, 214, 230, 235, 238, 242, 247, 248, 252, 271, 272, 287, 306, 309, 322, 323,
		332, 340, 346, 352, 377, 379, 394, 408, 410, 411, 417, 432, 435, 437, 450, 464, 479, 490, 491, 493}
	var got []int
	for _, q := range Sample(qs, 60, 42) {
		n, err := strconv.Atoi(q.ID)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, n)
	}
	sort.Ints(got)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sample changed:\n got  %v\n want %v", got, want)
	}
}
