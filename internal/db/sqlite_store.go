// Package db encapsulates local SQLite and vector index behavior.
package db

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/llm"
)

// Store provides operations for the primary SQLite persistence layer.
type Store interface {
	InitSchema() error
	SaveTables(schemas []TableSchema) error
	GetTables() ([]TableSchema, error)
	GetTableByName(tName string) (*TableSchema, error)
	GetTablesByFilter(missingIntent, autoIntent, manualIntent bool, search string) ([]TableSchema, error)
	FindRelevantTables(query string, topK int, embedder llm.Client, model string) ([]TableSchema, error)
	UpdateIntent(tableName, intent, source string, confidence float64) error
	SaveEmbedding(tableName string, vector []float32) error
}

// SQLiteStore implements the Store interface natively in SQLite.
type SQLiteStore struct {
	DB  *sql.DB
	Log *slog.Logger
}

func NewSQLiteStore(db *sql.DB, logger *slog.Logger) *SQLiteStore {
	return &SQLiteStore{DB: db, Log: logger}
}

func (s *SQLiteStore) InitSchema() error {
	s.Log.Info("initializing sqlite store schema")

	query := `
	CREATE TABLE IF NOT EXISTS tables (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT UNIQUE NOT NULL,
		intent TEXT,
		intent_source TEXT,
		intent_confidence REAL,
		embedding BLOB
	);

	CREATE TABLE IF NOT EXISTS columns (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		table_id INTEGER NOT NULL,
		name TEXT NOT NULL,
		type TEXT,
		not_null BOOLEAN,
		default_value TEXT,
		primary_key BOOLEAN,
		is_foreign_key BOOLEAN,
		ref_table TEXT,
		ref_column TEXT,
		semantic_hint TEXT,
		FOREIGN KEY(table_id) REFERENCES tables(id) ON DELETE CASCADE
	);

	CREATE TABLE IF NOT EXISTS relationships (
		from_table TEXT,
		to_table TEXT,
		from_column TEXT,
		to_column TEXT
	);
	`
	_, err := s.DB.Exec(query)
	return err
}

func (s *SQLiteStore) SaveTables(schemas []TableSchema) error {
	s.Log.Info("saving schema tables to store", "count", len(schemas))
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // rollbacks if not committed

	// For simplicity, we can clear existing and replace, since ExtractSchema captures the current state
	_, _ = tx.Exec("DELETE FROM tables")
	_, _ = tx.Exec("DELETE FROM columns")
	_, _ = tx.Exec("DELETE FROM relationships")

	stmtTable, err := tx.Prepare("INSERT INTO tables (name, intent, intent_source, intent_confidence) VALUES (?, ?, ?, ?)")
	if err != nil {
		return err
	}
	defer stmtTable.Close()

	stmtCol, err := tx.Prepare(`INSERT INTO columns 
		(table_id, name, type, not_null, default_value, primary_key, is_foreign_key, ref_table, ref_column, semantic_hint) 
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmtCol.Close()

	stmtRel, err := tx.Prepare("INSERT INTO relationships (from_table, to_table, from_column, to_column) VALUES (?, ?, ?, ?)")
	if err != nil {
		return err
	}
	defer stmtRel.Close()

	for _, ts := range schemas {
		res, err := stmtTable.Exec(ts.TableName, ts.Intent, ts.IntentSource, ts.IntentConfidence)
		if err != nil {
			return err
		}
		tableID, _ := res.LastInsertId()
		// fmt.Println("Columns for table:", ts.Columns)

		for _, col := range ts.Columns {
			_, err = stmtCol.Exec(tableID, col.Name, col.Type, col.NotNull, col.DefaultVal, col.PrimaryKey, col.IsForeignKey, col.RefTable, col.RefColumn, col.SemanticHint)
			if err != nil {
				return err
			}
		}

		for _, fk := range ts.ForeignKeys {
			_, err = stmtRel.Exec(fk.FromTable, fk.ToTable, fk.FromColumn, fk.ToColumn)
			if err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (s *SQLiteStore) getTablesInternal(query string, args ...any) ([]TableSchema, error) {
	rows, err := s.DB.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tables []*TableSchema
	tableMap := make(map[int64]*TableSchema)

	for rows.Next() {
		var id int64
		var name string
		var intent, source sql.NullString
		var conf sql.NullFloat64
		var emb []byte

		if err := rows.Scan(&id, &name, &intent, &source, &conf, &emb); err != nil {
			return nil, err
		}

		ts := &TableSchema{TableName: name}

		if intent.Valid {
			ts.Intent = intent.String
		}
		if source.Valid {
			ts.IntentSource = source.String
		}
		if conf.Valid {
			ts.IntentConfidence = conf.Float64
		}
		if len(emb) > 0 {
			var fl []float32
			if err := json.Unmarshal(emb, &fl); err == nil {
				ts.Embedding = fl
			}
		}

		tables = append(tables, ts)
		tableMap[id] = ts
	}

	// --- Load columns ---
	cRows, err := s.DB.Query(`
		SELECT table_id, name, type, not_null, default_value, primary_key, is_foreign_key, ref_table, ref_column, semantic_hint 
		FROM columns
	`)
	if err != nil {
		return nil, err
	}
	defer cRows.Close()

	for cRows.Next() {
		var tID int64
		var col ColumnData
		var def, refT, refC, sem sql.NullString

		if err := cRows.Scan(
			&tID,
			&col.Name,
			&col.Type,
			&col.NotNull,
			&def,
			&col.PrimaryKey,
			&col.IsForeignKey,
			&refT,
			&refC,
			&sem,
		); err != nil {
			return nil, err
		}

		if def.Valid {
			col.DefaultVal = &def.String
		}
		if refT.Valid {
			col.RefTable = refT.String
		}
		if refC.Valid {
			col.RefColumn = refC.String
		}
		if sem.Valid {
			col.SemanticHint = sem.String
		}

		if ts, ok := tableMap[tID]; ok {
			ts.Columns = append(ts.Columns, col)
		} else {
			// fmt.Println("Column with unknown table_id:", tID)
		}
	}

	// --- Load relationships ---
	fkRows, err := s.DB.Query(`
		SELECT from_table, to_table, from_column, to_column 
		FROM relationships
	`)
	if err != nil {
		return nil, err
	}
	defer fkRows.Close()

	for fkRows.Next() {
		var fk ForeignKey
		if err := fkRows.Scan(&fk.FromTable, &fk.ToTable, &fk.FromColumn, &fk.ToColumn); err != nil {
			return nil, err
		}

		// relationships still use table name (that’s fine)
		for i := range tables {
			if tables[i].TableName == fk.FromTable {
				tables[i].ForeignKeys = append(tables[i].ForeignKeys, fk)
				break
			}
		}
	}

	result := make([]TableSchema, len(tables))
	for i, t := range tables {
		result[i] = *t
	}

	return result, nil
}

func (s *SQLiteStore) GetTables() ([]TableSchema, error) {
	return s.getTablesInternal("SELECT id, name, intent, intent_source, intent_confidence, embedding FROM tables ORDER BY name")
}

func (s *SQLiteStore) GetTableByName(tName string) (*TableSchema, error) {
	tables, err := s.getTablesInternal(
		"SELECT id, name, intent, intent_source, intent_confidence, embedding FROM tables WHERE name = ? LIMIT 1",
		tName,
	)
	if err != nil {
		return nil, err
	}
	if len(tables) == 0 {
		return nil, nil
	}

	return &tables[0], nil
}

func (s *SQLiteStore) GetTablesByFilter(missingIntent, autoIntent, manualIntent bool, search string) ([]TableSchema, error) {
	var conditions []string
	var args []any

	if missingIntent {
		conditions = append(conditions, "intent_source IS NULL OR intent_source = ''")
	}
	if autoIntent {
		conditions = append(conditions, "intent_source = 'auto'")
	}
	if manualIntent {
		conditions = append(conditions, "intent_source = 'manual'")
	}

	var whereClause string
	if len(conditions) > 0 {
		whereClause = " WHERE (" + strings.Join(conditions, " OR ") + ")"
	}

	if search != "" {
		if whereClause == "" {
			whereClause = " WHERE name LIKE ?"
		} else {
			whereClause += " AND name LIKE ?"
		}
		args = append(args, search+"%")
	}

	query := "SELECT id, name, intent, intent_source, intent_confidence, embedding FROM tables" + whereClause + " ORDER BY name"
	return s.getTablesInternal(query, args...)
}

func (s *SQLiteStore) UpdateIntent(tableName, intent, source string, confidence float64) error {
	_, err := s.DB.Exec("UPDATE tables SET intent = ?, intent_source = ?, intent_confidence = ? WHERE name = ?", intent, source, confidence, tableName)
	return err
}

func (s *SQLiteStore) SaveEmbedding(tableName string, vector []float32) error {
	b, _ := json.Marshal(vector)
	_, err := s.DB.Exec("UPDATE tables SET embedding = ? WHERE name = ?", b, tableName)
	return err
}

func (s *SQLiteStore) FindRelevantTables(query string, topK int, embedder llm.Client, model string) ([]TableSchema, error) {
	s.Log.Info("generating embedding for semantic search query")
	queryEmb, err := embedder.Embed(model, query)
	if err != nil {
		return nil, fmt.Errorf("failed to generate embedding: %w", err)
	}

	vecJSON, _ := json.Marshal(queryEmb)
	sqlQuery := `
		SELECT id, name, intent, intent_source, intent_confidence, embedding 
		FROM tables 
		ORDER BY vec_distance_cosine(embedding, ?) 
		LIMIT ?
	`

	tables, err := s.getTablesInternal(sqlQuery, string(vecJSON), topK)
	if err == nil && len(tables) > 0 {
		return tables, nil
	}

	s.Log.Debug("sqlite-vec sql query failed or unavailable, using in-memory vector fallback", "err", err)

	allTables, err := s.GetTables()
	if err != nil {
		return nil, err
	}

	type scoredTable struct {
		Table TableSchema
		Score float32
	}
	var scored []scoredTable

	for _, t := range allTables {
		if len(t.Embedding) > 0 {
			score := cosineSimilarity(queryEmb, t.Embedding)
			scored = append(scored, scoredTable{Table: t, Score: score})
		}
	}

	sort.Slice(scored, func(i, j int) bool {
		return scored[i].Score > scored[j].Score
	})

	var res []TableSchema
	for i := 0; i < topK && i < len(scored); i++ {
		res = append(res, scored[i].Table)
	}
	return res, nil
}

func cosineSimilarity(a, b []float32) float32 {
	if len(a) != len(b) {
		return 0
	}
	var dot, magA, magB float32
	for i := range a {
		dot += a[i] * b[i]
		magA += a[i] * a[i]
		magB += b[i] * b[i]
	}
	if magA == 0 || magB == 0 {
		return 0
	}
	return dot / (float32(math.Sqrt(float64(magA))) * float32(math.Sqrt(float64(magB))))
}
