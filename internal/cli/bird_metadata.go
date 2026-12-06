package cli

import (
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/llm"
)

// utf8BOM is stripped from the first CSV field (some BIRD files start with one).
var utf8BOM = string([]byte{0xEF, 0xBB, 0xBF})

// birdColumnDesc is one row of a BIRD database_description/<table>.csv file.
type birdColumnDesc struct {
	Original    string
	Expanded    string
	Description string
	Format      string
	Values      string
}

// birdSQLitePath returns the .sqlite file of one BIRD database folder.
func birdSQLitePath(dbRoot, dbID string) (string, error) {
	p := filepath.Join(dbRoot, dbID, dbID+".sqlite")
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("database file for %s not found at %s: %w", dbID, p, err)
	}
	return p, nil
}

// readOnlySQLiteURL opens a SQLite file read-only, so neither the agent nor
// the scorer can ever change a benchmark database.
func readOnlySQLiteURL(path string) string {
	return "file:" + filepath.ToSlash(path) + "?mode=ro"
}

// readBirdDescriptions reads database_description/<table>.csv (file name
// matched case-insensitively). A missing file returns an empty map.
func readBirdDescriptions(dbDir, table string) (map[string]birdColumnDesc, error) {
	descDir := filepath.Join(dbDir, "database_description")
	entries, err := os.ReadDir(descDir)
	if err != nil {
		return map[string]birdColumnDesc{}, nil
	}

	var file string
	for _, e := range entries {
		name := e.Name()
		if strings.EqualFold(strings.TrimSuffix(name, filepath.Ext(name)), table) && strings.EqualFold(filepath.Ext(name), ".csv") {
			file = filepath.Join(descDir, name)
			break
		}
	}
	if file == "" {
		return map[string]birdColumnDesc{}, nil
	}

	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	r := csv.NewReader(f)
	r.LazyQuotes = true
	r.FieldsPerRecord = -1
	r.TrimLeadingSpace = true

	out := map[string]birdColumnDesc{}
	header := true
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		if header {
			header = false
			continue
		}
		get := func(i int) string {
			if i < len(rec) {
				return strings.TrimSpace(strings.TrimPrefix(rec[i], utf8BOM))
			}
			return ""
		}
		d := birdColumnDesc{Original: get(0), Expanded: get(1), Description: get(2), Format: get(3), Values: get(4)}
		if d.Original == "" {
			continue
		}
		out[strings.ToLower(d.Original)] = d
	}
	return out, nil
}

func truncateText(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

// columnHint turns one description row into a short semantic hint.
func (d birdColumnDesc) columnHint() string {
	parts := make([]string, 0, 3)
	if d.Expanded != "" && !strings.EqualFold(d.Expanded, d.Original) {
		parts = append(parts, d.Expanded)
	}
	if d.Description != "" && !strings.EqualFold(d.Description, d.Original) && !strings.EqualFold(d.Description, d.Expanded) {
		parts = append(parts, d.Description)
	}
	if d.Values != "" {
		parts = append(parts, "values: "+d.Values)
	}
	return truncateText(strings.Join(parts, "; "), 240)
}

// prepareBirdStore builds (or reuses) the sqllm metadata store for one BIRD
// database: schema from the SQLite file, table intents and column hints from
// BIRD's description CSVs (no LLM calls), embeddings from the embedder.
//
// descRoot holds the BIRD description CSVs (<descRoot>/<db>/database_description);
// empty means dbRoot. Padded benchmark copies live elsewhere and point back to
// the original BIRD folder for descriptions. The cached store's file name
// includes a hash of dbRoot, so each padded level gets its own cache.
func prepareBirdStore(dbRoot, descRoot, dbID, workDir string, embedder llm.Client, embeddingModel string, log *slog.Logger) (db.Store, func(), error) {
	if strings.TrimSpace(descRoot) == "" {
		descRoot = dbRoot
	}
	sqlitePath, err := birdSQLitePath(dbRoot, dbID)
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(workDir, 0755); err != nil {
		return nil, nil, err
	}
	absRoot, _ := filepath.Abs(dbRoot)
	sum := sha256.Sum256([]byte(strings.ToLower(absRoot)))
	metaPath := filepath.Join(workDir, fmt.Sprintf("%s-%x.meta.db", dbID, sum[:4]))

	storeDB, err := sql.Open("sqlite3", metaPath)
	if err != nil {
		return nil, nil, fmt.Errorf("open metadata store: %w", err)
	}
	cleanup := func() { _ = storeDB.Close() }
	store := db.NewSQLiteStore(storeDB, log)
	if err := store.InitSchema(); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("init metadata store: %w", err)
	}

	if existing, err := store.GetTables(); err == nil && len(existing) > 0 {
		ready := true
		for _, t := range existing {
			if len(t.Embedding) == 0 || strings.TrimSpace(t.Intent) == "" {
				ready = false
				break
			}
		}
		if ready {
			log.Info("reusing BIRD metadata store", "db", dbID, "tables", len(existing))
			return store, cleanup, nil
		}
	}

	targetDB, err := sql.Open("sqlite3", readOnlySQLiteURL(sqlitePath))
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("open %s: %w", dbID, err)
	}
	defer targetDB.Close()

	extractor := &db.DBExtractor{DB: targetDB, Driver: "sqlite3", Log: log}
	schemas, err := extractor.ExtractSchema()
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("extract schema of %s: %w", dbID, err)
	}
	if err := store.SaveTables(schemas); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("save schema of %s: %w", dbID, err)
	}

	dbDir := filepath.Join(descRoot, dbID)
	for _, t := range schemas {
		descs, err := readBirdDescriptions(dbDir, t.TableName)
		if err != nil {
			cleanup()
			return nil, nil, err
		}

		hintLines := make([]string, 0, len(t.Columns))
		descSnippets := make([]string, 0, 6)
		for _, col := range t.Columns {
			d, ok := descs[strings.ToLower(strings.TrimSpace(col.Name))]
			if !ok {
				continue
			}
			hint := d.columnHint()
			if hint == "" {
				continue
			}
			if err := store.UpdateColumnHint(t.TableName, col.Name, hint); err != nil {
				cleanup()
				return nil, nil, fmt.Errorf("store hint %s.%s: %w", t.TableName, col.Name, err)
			}
			hintLines = append(hintLines, col.Name+": "+hint)
			if len(descSnippets) < 6 && d.Description != "" {
				descSnippets = append(descSnippets, truncateText(d.Description, 50))
			}
		}

		intent := fmt.Sprintf("Table %s with %d columns", t.TableName, len(t.Columns))
		if len(descSnippets) > 0 {
			intent += ", covering: " + strings.Join(descSnippets, "; ")
		}
		intent = truncateText(intent, 320)
		if err := store.UpdateIntent(t.TableName, intent, "manual", 1.0); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("store intent %s: %w", t.TableName, err)
		}

		embedText := intent
		if len(hintLines) > 0 {
			embedText += "\n\nColumns:\n- " + strings.Join(hintLines, "\n- ")
		}
		vec, err := embedder.Embed(embeddingModel, truncateText(embedText, 6000))
		if err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("embed %s: %w", t.TableName, err)
		}
		if err := store.SaveEmbedding(t.TableName, vec); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("save embedding %s: %w", t.TableName, err)
		}
	}

	log.Info("built BIRD metadata store", "db", dbID, "tables", len(schemas), "path", metaPath)
	return store, cleanup, nil
}
