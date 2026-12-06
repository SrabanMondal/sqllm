// Package bench builds and describes text-to-SQL benchmarks: datasets of
// questions over SQLite databases (BIRD, Spider), and schema-scaled copies of
// those databases padded with distractor tables.
package bench

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	_ "github.com/SrabanMondal/text2sql/internal/db" // registers the SQLite driver
)

// Question is one benchmark case in a dataset-independent shape.
type Question struct {
	ID         string
	DBID       string
	Text       string
	Evidence   string
	GoldSQL    string
	Difficulty string
}

// Dataset is a benchmark: questions plus the SQLite databases they run on.
// Each benchmark format gets an adapter that implements it.
type Dataset interface {
	Name() string
	Questions() ([]Question, error)
	DBIDs() ([]string, error)
	DatabasePath(dbID string) (string, error)
}

// ---------- BIRD ----------

// BIRD adapts BIRD Mini-Dev: a JSONL question file and dev_databases/<db>/<db>.sqlite.
type BIRD struct {
	QuestionsPath string // mini_dev_sqlite.jsonl
	DBRoot        string // dev_databases
}

func (BIRD) Name() string { return "bird" }

func (b BIRD) Questions() ([]Question, error) {
	f, err := os.Open(b.QuestionsPath)
	if err != nil {
		return nil, fmt.Errorf("bird questions: %w", err)
	}
	defer f.Close()

	var out []Question
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var raw struct {
			QuestionID int    `json:"question_id"`
			DBID       string `json:"db_id"`
			Question   string `json:"question"`
			Evidence   string `json:"evidence"`
			SQL        string `json:"SQL"`
			Difficulty string `json:"difficulty"`
		}
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			return nil, fmt.Errorf("bird questions: %w", err)
		}
		out = append(out, Question{
			ID: fmt.Sprint(raw.QuestionID), DBID: raw.DBID, Text: raw.Question,
			Evidence: raw.Evidence, GoldSQL: raw.SQL, Difficulty: raw.Difficulty,
		})
	}
	return out, sc.Err()
}

func (b BIRD) DBIDs() ([]string, error) { return dbDirs(b.DBRoot) }

func (b BIRD) DatabasePath(dbID string) (string, error) {
	return existing(filepath.Join(b.DBRoot, dbID, dbID+".sqlite"))
}

// ---------- Spider 1.0 ----------

// Spider adapts Spider 1.0: <root>/test_database/<db>/<db>.sqlite (206 databases,
// a superset of database/) and dev.json questions.
type Spider struct {
	Root string // the spider_data folder
}

func (Spider) Name() string { return "spider" }

func (s Spider) Questions() ([]Question, error) {
	data, err := os.ReadFile(filepath.Join(s.Root, "dev.json"))
	if err != nil {
		return nil, fmt.Errorf("spider questions: %w", err)
	}
	var raw []struct {
		DBID     string `json:"db_id"`
		Question string `json:"question"`
		Query    string `json:"query"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("spider questions: %w", err)
	}
	out := make([]Question, 0, len(raw))
	for i, r := range raw {
		out = append(out, Question{ID: fmt.Sprintf("dev%d", i), DBID: r.DBID, Text: r.Question, GoldSQL: r.Query})
	}
	return out, nil
}

func (s Spider) DBIDs() ([]string, error) { return dbDirs(filepath.Join(s.Root, "test_database")) }

func (s Spider) DatabasePath(dbID string) (string, error) {
	return existing(filepath.Join(s.Root, "test_database", dbID, dbID+".sqlite"))
}

// ---------- helpers ----------

func dbDirs(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, e.Name(), e.Name()+".sqlite")); err == nil {
			ids = append(ids, e.Name())
		}
	}
	sort.Strings(ids)
	return ids, nil
}

func existing(p string) (string, error) {
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("database file not found: %s", p)
	}
	return p, nil
}
