package bench

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ---------- Spider 2.0-Lite (SQLite tasks) ----------

// Spider2Lite adapts the SQLite part of Spider 2.0-Lite: the "local" tasks of
// spider2-lite.jsonl, run on the local SQLite databases and scored against the
// gold result CSVs with the official rules (ScoreSpider2).
//
// Root is the spider2-lite folder of the Spider2 repository (spider2-lite.jsonl,
// evaluation_suite/gold, resource/documents). DBRoot holds the databases as
// <db>/<db>.sqlite, the same layout as BIRD.
//
// Question IDs are the number of the instance id in decimal ("local002" → "2"),
// so the BIRD tooling (integer ids, resume keys, the spend ledger) works as it
// is; Spider2InstanceID turns it back.
type Spider2Lite struct {
	Root   string
	DBRoot string
}

func (Spider2Lite) Name() string { return "spider2-lite" }

var spider2LocalID = regexp.MustCompile(`^local(\d+)$`)

// Spider2InstanceID is the Spider 2.0 instance id of a question ID.
func Spider2InstanceID(id string) string {
	n, err := strconv.Atoi(id)
	if err != nil {
		return id
	}
	return fmt.Sprintf("local%03d", n)
}

type spider2Record struct {
	InstanceID        string  `json:"instance_id"`
	DB                string  `json:"db"`
	Question          string  `json:"question"`
	ExternalKnowledge *string `json:"external_knowledge"`
}

// Questions reads the local tasks. A task's external-knowledge document, when
// it has one, becomes its evidence; its gold SQL is read when the suite ships
// one (most tasks have only gold results).
func (s Spider2Lite) Questions() ([]Question, error) {
	f, err := os.Open(filepath.Join(s.Root, "spider2-lite.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("spider2-lite questions: %w", err)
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
		var r spider2Record
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			return nil, fmt.Errorf("spider2-lite questions: %w", err)
		}
		m := spider2LocalID.FindStringSubmatch(r.InstanceID)
		if m == nil {
			continue // BigQuery and Snowflake tasks
		}
		n, _ := strconv.Atoi(m[1])
		q := Question{ID: strconv.Itoa(n), DBID: r.DB, Text: r.Question, Difficulty: "lite"}
		if r.ExternalKnowledge != nil && strings.TrimSpace(*r.ExternalKnowledge) != "" {
			doc, err := os.ReadFile(filepath.Join(s.Root, "resource", "documents", *r.ExternalKnowledge))
			if err != nil {
				return nil, fmt.Errorf("%s: external knowledge: %w", r.InstanceID, err)
			}
			q.Evidence = strings.TrimSpace(string(doc))
		}
		if sqlText, err := os.ReadFile(filepath.Join(s.goldDir(), "sql", r.InstanceID+".sql")); err == nil {
			q.GoldSQL = strings.TrimSpace(string(sqlText))
		}
		out = append(out, q)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("spider2-lite: no local (SQLite) tasks in %s", s.Root)
	}
	return out, nil
}

func (s Spider2Lite) DBIDs() ([]string, error) { return dbDirs(s.DBRoot) }

func (s Spider2Lite) DatabasePath(dbID string) (string, error) {
	return existing(filepath.Join(s.DBRoot, dbID, dbID+".sqlite"))
}

func (s Spider2Lite) goldDir() string { return filepath.Join(s.Root, "evaluation_suite", "gold") }

// Spider2Gold is what the official scorer compares a prediction with.
type Spider2Gold struct {
	Files []string // gold result CSVs; a prediction must match one
	// Single is true when the gold is one <id>.csv (not <id>_a.csv, ...); the
	// official scorer treats condition_cols differently in the two cases.
	Single        bool
	ConditionCols any // raw condition_cols from spider2lite_eval.jsonl (decoded JSON)
	IgnoreOrder   bool
}

// Gold returns the gold files and scoring settings of one question ID.
func (s Spider2Lite) Gold(id string) (Spider2Gold, error) {
	inst := Spider2InstanceID(id)
	var g Spider2Gold
	resDir := filepath.Join(s.goldDir(), "exec_result")
	if p := filepath.Join(resDir, inst+".csv"); fileExists(p) {
		g.Files, g.Single = []string{p}, true
	} else {
		entries, err := os.ReadDir(resDir)
		if err != nil {
			return g, err
		}
		re := regexp.MustCompile(`^` + regexp.QuoteMeta(inst) + `(_[a-z])?\.csv$`)
		for _, e := range entries {
			if re.MatchString(e.Name()) {
				g.Files = append(g.Files, filepath.Join(resDir, e.Name()))
			}
		}
		sort.Strings(g.Files)
	}
	if len(g.Files) == 0 {
		return g, fmt.Errorf("%s: no gold result file", inst)
	}

	f, err := os.Open(filepath.Join(s.goldDir(), "spider2lite_eval.jsonl"))
	if err != nil {
		return g, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		var r struct {
			InstanceID    string `json:"instance_id"`
			ConditionCols any    `json:"condition_cols"`
			IgnoreOrder   bool   `json:"ignore_order"`
		}
		if json.Unmarshal(sc.Bytes(), &r) != nil || r.InstanceID != inst {
			continue
		}
		g.ConditionCols, g.IgnoreOrder = r.ConditionCols, r.IgnoreOrder
		return g, nil
	}
	if err := sc.Err(); err != nil {
		return g, err
	}
	return g, nil // no eval entry: all columns, order kept (the official defaults)
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}
