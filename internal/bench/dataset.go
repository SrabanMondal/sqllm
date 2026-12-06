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
	"strconv"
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
// Question IDs are BIRD's integer question_id written in decimal.
type BIRD struct {
	QuestionsPath string // mini_dev_sqlite.jsonl
	DBRoot        string // dev_databases
	// DescRoot holds BIRD's description CSVs (<DescRoot>/<db>/database_description).
	// Empty means DBRoot. Padded benchmark levels live elsewhere and point
	// this back to the original BIRD folder.
	DescRoot string
}

func (BIRD) Name() string { return "bird" }

// birdRecord is one line of mini_dev_sqlite.jsonl.
type birdRecord struct {
	QuestionID int    `json:"question_id"`
	DBID       string `json:"db_id"`
	Question   string `json:"question"`
	Evidence   string `json:"evidence"`
	SQL        string `json:"SQL"`
	Difficulty string `json:"difficulty"`
}

// Questions reads a JSONL file (one question per line) or a JSON array.
// Every question must have db_id, question and SQL.
func (b BIRD) Questions() ([]Question, error) {
	data, err := os.ReadFile(b.QuestionsPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read questions file: %w", err)
	}

	trimmed := strings.TrimSpace(string(data))
	var raw []birdRecord
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal([]byte(trimmed), &raw); err != nil {
			return nil, fmt.Errorf("failed to parse questions JSON array: %w", err)
		}
	} else {
		sc := bufio.NewScanner(strings.NewReader(trimmed))
		sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
		line := 0
		for sc.Scan() {
			line++
			text := strings.TrimSpace(sc.Text())
			if text == "" {
				continue
			}
			var r birdRecord
			if err := json.Unmarshal([]byte(text), &r); err != nil {
				return nil, fmt.Errorf("questions line %d: %w", line, err)
			}
			raw = append(raw, r)
		}
		if err := sc.Err(); err != nil {
			return nil, err
		}
	}

	out := make([]Question, 0, len(raw))
	for i, r := range raw {
		if strings.TrimSpace(r.DBID) == "" || strings.TrimSpace(r.Question) == "" || strings.TrimSpace(r.SQL) == "" {
			return nil, fmt.Errorf("question %d (index %d) is missing db_id, question or SQL", r.QuestionID, i)
		}
		out = append(out, Question{
			ID: strconv.Itoa(r.QuestionID), DBID: r.DBID, Text: r.Question,
			Evidence: r.Evidence, GoldSQL: r.SQL, Difficulty: r.Difficulty,
		})
	}
	return out, nil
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
