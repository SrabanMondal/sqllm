package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strings"
)

// BirdQuestion is one BIRD Mini-Dev case (mini_dev_sqlite.jsonl).
type BirdQuestion struct {
	QuestionID int    `json:"question_id"`
	DBID       string `json:"db_id"`
	Question   string `json:"question"`
	Evidence   string `json:"evidence"`
	SQL        string `json:"SQL"`
	Difficulty string `json:"difficulty"`
}

// LoadBirdQuestions reads a JSONL file (one question per line) or a JSON array.
func LoadBirdQuestions(path string) ([]BirdQuestion, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read questions file: %w", err)
	}

	trimmed := strings.TrimSpace(string(data))
	var out []BirdQuestion
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
			return nil, fmt.Errorf("failed to parse questions JSON array: %w", err)
		}
	} else {
		scanner := bufio.NewScanner(strings.NewReader(trimmed))
		scanner.Buffer(make([]byte, 1024*1024), 16*1024*1024)
		line := 0
		for scanner.Scan() {
			line++
			text := strings.TrimSpace(scanner.Text())
			if text == "" {
				continue
			}
			var q BirdQuestion
			if err := json.Unmarshal([]byte(text), &q); err != nil {
				return nil, fmt.Errorf("questions line %d: %w", line, err)
			}
			out = append(out, q)
		}
		if err := scanner.Err(); err != nil {
			return nil, err
		}
	}

	for i, q := range out {
		if strings.TrimSpace(q.DBID) == "" || strings.TrimSpace(q.Question) == "" || strings.TrimSpace(q.SQL) == "" {
			return nil, fmt.Errorf("question %d (index %d) is missing db_id, question or SQL", q.QuestionID, i)
		}
	}
	return out, nil
}

// SampleBirdQuestions picks n questions spread across databases in proportion
// to how many questions each database has (largest-remainder rounding), with
// a fixed seed so every run with the same seed gets the same sample.
// n <= 0 or n >= len(qs) returns all questions.
func SampleBirdQuestions(qs []BirdQuestion, n int, seed int64) []BirdQuestion {
	if n <= 0 || n >= len(qs) {
		out := append([]BirdQuestion(nil), qs...)
		sortBirdQuestions(out)
		return out
	}

	byDB := map[string][]BirdQuestion{}
	for _, q := range qs {
		byDB[q.DBID] = append(byDB[q.DBID], q)
	}
	dbs := make([]string, 0, len(byDB))
	for db := range byDB {
		dbs = append(dbs, db)
	}
	sort.Strings(dbs)

	type share struct {
		db        string
		take      int
		remainder float64
	}
	shares := make([]share, 0, len(dbs))
	assigned := 0
	for _, db := range dbs {
		exact := float64(n) * float64(len(byDB[db])) / float64(len(qs))
		take := int(exact)
		shares = append(shares, share{db: db, take: take, remainder: exact - float64(take)})
		assigned += take
	}
	sort.SliceStable(shares, func(i, j int) bool { return shares[i].remainder > shares[j].remainder })
	for i := 0; assigned < n; i = (i + 1) % len(shares) {
		if shares[i].take < len(byDB[shares[i].db]) {
			shares[i].take++
			assigned++
		}
	}

	rng := rand.New(rand.NewSource(seed))
	var out []BirdQuestion
	sort.Slice(shares, func(i, j int) bool { return shares[i].db < shares[j].db })
	for _, s := range shares {
		pool := append([]BirdQuestion(nil), byDB[s.db]...)
		sortBirdQuestions(pool)
		rng.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
		out = append(out, pool[:s.take]...)
	}
	sortBirdQuestions(out)
	return out
}

func sortBirdQuestions(qs []BirdQuestion) {
	sort.SliceStable(qs, func(i, j int) bool {
		if qs[i].DBID != qs[j].DBID {
			return qs[i].DBID < qs[j].DBID
		}
		return qs[i].QuestionID < qs[j].QuestionID
	})
}

// birdPrompt is the question the model sees, with BIRD's evidence appended
// as a hint when evidence is on (the usual BIRD setting).
func birdPrompt(q BirdQuestion, withEvidence bool) string {
	text := strings.TrimSpace(q.Question)
	if withEvidence && strings.TrimSpace(q.Evidence) != "" {
		text += "\nEvidence (business definitions you must follow): " + strings.TrimSpace(q.Evidence)
	}
	return text
}
