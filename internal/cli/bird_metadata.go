package cli

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/bench"
	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/folder"
	"github.com/SrabanMondal/text2sql/internal/llm"
)

// readOnlySQLiteURL opens a SQLite file read-only, so neither the agent nor
// the scorer can ever change a benchmark database.
func readOnlySQLiteURL(path string) string {
	return "file:" + filepath.ToSlash(path) + "?mode=ro"
}

func truncateText(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

// benchStorePath is where the cached metadata store of one benchmark database
// lives: <workDir>/<dbID>-<hash>.meta.db, hashing the lower-cased absolute
// folder that holds <db>/<db>.sqlite (BIRD's --db-root). Each padded level
// gets its own cache. Do not change the formula: existing caches (with their
// table embeddings) are found by this name.
func benchStorePath(workDir, dbID, sqlitePath string) string {
	root := filepath.Dir(filepath.Dir(sqlitePath))
	absRoot, _ := filepath.Abs(root)
	sum := sha256.Sum256([]byte(strings.ToLower(absRoot)))
	return filepath.Join(workDir, fmt.Sprintf("%s-%x.meta.db", dbID, sum[:4]))
}

// prepareBirdStore builds (or reuses) the sqllm metadata store for one
// benchmark database: schema from the dataset's SQLite file, table intents and
// column hints from the dataset's column descriptions when it is a
// bench.Describer (no LLM calls), embeddings from the embedder, and column
// profiles made with the given privacy mode ("" = samples). A cached store
// whose profiles are missing or were made with another mode gets new profiles
// without being embedded again.
func prepareBirdStore(ds bench.Dataset, dbID, workDir string, embedder llm.Client, embeddingModel, privacy string, log *slog.Logger) (db.Store, func(), error) {
	privacy, err := db.ParsePrivacy(privacy)
	if err != nil {
		return nil, nil, err
	}
	sqlitePath, err := ds.DatabasePath(dbID)
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(workDir, 0755); err != nil {
		return nil, nil, err
	}
	metaPath := benchStorePath(workDir, dbID, sqlitePath)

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
			if err := ensureBirdProfiles(store, sqlitePath, dbID, privacy, log); err != nil {
				cleanup()
				return nil, nil, err
			}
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

	describer, _ := ds.(bench.Describer)
	for _, t := range schemas {
		descs := map[string]bench.ColumnDesc{}
		if describer != nil {
			descs, err = describer.ColumnDescriptions(dbID, t.TableName)
			if err != nil {
				cleanup()
				return nil, nil, err
			}
		}

		hintLines := make([]string, 0, len(t.Columns))
		descSnippets := make([]string, 0, 6)
		for _, col := range t.Columns {
			d, ok := descs[strings.ToLower(strings.TrimSpace(col.Name))]
			if !ok {
				continue
			}
			hint := d.Hint()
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
		} else {
			// No column descriptions (Spider 2.0 ships none): the column
			// names are the only signal routing has besides the table name.
			names := make([]string, 0, len(t.Columns))
			for _, col := range t.Columns {
				names = append(names, col.Name)
			}
			embedText += "\n\nColumns: " + strings.Join(names, ", ")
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

	if _, err := ensureProfiles(context.Background(), store, targetDB, "sqlite3", privacy, log); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("profile %s: %w", dbID, err)
	}

	log.Info("built BIRD metadata store", "db", dbID, "tables", len(schemas), "path", metaPath)
	return store, cleanup, nil
}

// birdFolderPath is the schema folder of a cached store:
// <workDir>/<dbID>-<hash>.folder next to <dbID>-<hash>.meta.db.
func birdFolderPath(metaPath string) string {
	return strings.TrimSuffix(metaPath, ".meta.db") + ".folder"
}

// prepareBirdFolder brings the schema folder next to a cached store up to
// date with the store and returns its path. The compile has no LLM pass ($0):
// it writes a missing folder, rewrites only what changed in a stale one, and
// leaves a current one, LLM-written text included, as it is. A folder
// compiled under another privacy mode is re-rendered under this one.
func prepareBirdFolder(store folder.TableSource, metaPath, dbID, privacy string, log *slog.Logger) (string, error) {
	dir := birdFolderPath(metaPath)
	res, err := folder.Compile(context.Background(), store, &folder.DirFS{Root: dir}, folder.Options{Database: dbID, Privacy: privacy})
	if err != nil {
		return "", fmt.Errorf("compile schema folder of %s: %w", dbID, err)
	}
	log.Info("BIRD schema folder ready", "db", dbID, "path", dir, "written", res.Written, "unchanged", res.Unchanged,
		"tables", res.Tables, "areas", res.Areas, "map_tokens", res.RootTokens)
	return dir, nil
}

// ensureBirdProfiles adds or remakes the column profiles of a cached store
// (reading the benchmark database read-only), keeping its embeddings.
func ensureBirdProfiles(store *db.SQLiteStore, sqlitePath, dbID, privacy string, log *slog.Logger) error {
	need, err := store.TablesNeedingProfiles(privacy)
	if err != nil {
		return fmt.Errorf("check profiles of %s: %w", dbID, err)
	}
	if len(need) == 0 {
		return nil
	}
	targetDB, err := sql.Open("sqlite3", readOnlySQLiteURL(sqlitePath))
	if err != nil {
		return fmt.Errorf("open %s: %w", dbID, err)
	}
	defer targetDB.Close()
	n, err := ensureProfiles(context.Background(), store, targetDB, "sqlite3", privacy, log)
	if err != nil {
		return fmt.Errorf("profile %s: %w", dbID, err)
	}
	log.Info("added column profiles to cached BIRD store", "db", dbID, "tables", n, "privacy", privacy)
	return nil
}
