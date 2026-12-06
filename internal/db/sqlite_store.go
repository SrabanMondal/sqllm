// Package db encapsulates local SQLite and vector index behavior.
package db

import (
	"database/sql"
	"encoding/binary"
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
	DeleteTable(tableName string) error
	GetTables() ([]TableSchema, error)
	GetTableByName(tName string) (*TableSchema, error)
	GetTablesByFilter(missingIntent, autoIntent, manualIntent bool, search string) ([]TableSchema, error)
	FindRelevantTables(query string, topK int, embedder llm.Client, model string) ([]TableSchema, error)
	FindRelevantTablesWithThreshold(query string, topK int, threshold float32, embedder llm.Client, model string) ([]TableSchema, error)
	SearchTablesByKeyword(keyword string) ([]TableSchema, error)
	UpdateIntent(tableName, intent, source string, confidence float64) error
	UpdateColumnHint(tableName, columnName, hint string) error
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
		label TEXT,
		intent TEXT,
		intent_source TEXT,
		intent_confidence REAL,
		embedding BLOB,
		hash TEXT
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
	if _, err := s.DB.Exec(query); err != nil {
		return err
	}

	if err := s.ensureHashColumn(); err != nil {
		return err
	}

	if err := s.ensureLabelColumn(); err != nil {
		return err
	}

	if err := s.ensureIntentConfidenceColumn(); err != nil {
		return err
	}

	// Column profiles (JSON) and the privacy mode they were made with. Old
	// stores get both columns empty, which reads as "not profiled yet".
	if err := s.ensureColumnExists("columns", "profile", "TEXT"); err != nil {
		return err
	}
	if err := s.ensureColumnExists("tables", "profile_privacy", "TEXT"); err != nil {
		return err
	}

	return s.ensureEmbeddingBlobColumn()
}

func (s *SQLiteStore) SaveTables(schemas []TableSchema) error {
	s.Log.Info("saving schema tables to store", "count", len(schemas))
	if len(schemas) == 0 {
		return nil
	}

	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // rollbacks if not committed

	stmtTable, err := tx.Prepare("INSERT INTO tables (name, label, intent, intent_source, intent_confidence, hash, profile_privacy) VALUES (?, ?, ?, ?, ?, ?, ?)")
	if err != nil {
		return err
	}
	defer stmtTable.Close()

	stmtCol, err := tx.Prepare(`INSERT INTO columns
		(table_id, name, type, not_null, default_value, primary_key, is_foreign_key, ref_table, ref_column, semantic_hint, profile)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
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
		if err := s.deleteTableForUpsertTx(tx, ts.TableName); err != nil {
			return err
		}

		// A table saved with profiles keeps the mode they were made with;
		// without profiles it reads as "not profiled yet".
		var privacy any
		for _, col := range ts.Columns {
			if col.Profile != nil && col.Profile.Privacy != "" {
				privacy = col.Profile.Privacy
				break
			}
		}
		res, err := stmtTable.Exec(ts.TableName, ts.Label, ts.Intent, ts.IntentSource, ts.IntentConfidence, ts.SchemaHash, privacy)
		if err != nil {
			return err
		}
		tableID, _ := res.LastInsertId()

		for _, col := range ts.Columns {
			prof, err := encodeProfile(col.Profile)
			if err != nil {
				return fmt.Errorf("encode profile %s.%s: %w", ts.TableName, col.Name, err)
			}
			_, err = stmtCol.Exec(tableID, col.Name, col.Type, col.NotNull, col.DefaultVal, col.PrimaryKey, col.IsForeignKey, col.RefTable, col.RefColumn, col.SemanticHint, prof)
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

func (s *SQLiteStore) deleteTableForUpsertTx(tx *sql.Tx, tableName string) error {
	if _, err := tx.Exec("DELETE FROM relationships WHERE from_table = ?", tableName); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM columns WHERE table_id IN (SELECT id FROM tables WHERE name = ?)", tableName); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM tables WHERE name = ?", tableName); err != nil {
		return err
	}

	return nil
}

func (s *SQLiteStore) deleteTableFullyTx(tx *sql.Tx, tableName string) error {
	if _, err := tx.Exec("DELETE FROM relationships WHERE from_table = ? OR to_table = ?", tableName, tableName); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM columns WHERE table_id IN (SELECT id FROM tables WHERE name = ?)", tableName); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM tables WHERE name = ?", tableName); err != nil {
		return err
	}

	return nil
}

func (s *SQLiteStore) ensureHashColumn() error {
	return s.ensureColumnExists("tables", "hash", "TEXT")
}

func (s *SQLiteStore) ensureLabelColumn() error {
	return s.ensureColumnExists("tables", "label", "TEXT")
}

func (s *SQLiteStore) ensureIntentConfidenceColumn() error {
	return s.ensureColumnExists("tables", "intent_confidence", "REAL")
}

func (s *SQLiteStore) ensureEmbeddingBlobColumn() error {
	rows, err := s.DB.Query("PRAGMA table_info(tables)")
	if err != nil {
		return err
	}
	defer rows.Close()

	foundEmbedding := false
	for rows.Next() {
		var cid int
		var name string
		var declaredType string
		var notNull int
		var defaultValue sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &declaredType, &notNull, &defaultValue, &pk); err != nil {
			return err
		}

		if name != "embedding" {
			continue
		}

		foundEmbedding = true
		if strings.ToUpper(strings.TrimSpace(declaredType)) != "BLOB" {
			return fmt.Errorf("invalid tables.embedding column type %q: expected BLOB", declaredType)
		}
		break
	}

	if !foundEmbedding {
		if _, err := s.DB.Exec("ALTER TABLE tables ADD COLUMN embedding BLOB"); err != nil {
			return err
		}
	}

	return nil
}

func (s *SQLiteStore) ensureColumnExists(tableName, columnName, columnType string) error {
	rows, err := s.DB.Query(fmt.Sprintf("PRAGMA table_info(%s)", tableName))
	if err != nil {
		return err
	}
	defer rows.Close()

	hasColumn := false
	for rows.Next() {
		var cid int
		var name string
		var declaredType string
		var notNull int
		var defaultValue sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &declaredType, &notNull, &defaultValue, &pk); err != nil {
			return err
		}
		if name == columnName {
			hasColumn = true
			break
		}
	}

	if hasColumn {
		return nil
	}

	query := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", tableName, columnName, columnType)
	_, err = s.DB.Exec(query)
	return err
}

func (s *SQLiteStore) DeleteTable(tableName string) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.deleteTableFullyTx(tx, tableName); err != nil {
		return err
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
		var label sql.NullString
		var intent, source sql.NullString
		var conf sql.NullFloat64
		var emb []byte
		var hash sql.NullString

		if err := rows.Scan(&id, &name, &label, &intent, &source, &conf, &emb, &hash); err != nil {
			return nil, err
		}

		ts := &TableSchema{TableName: name}
		if label.Valid {
			ts.Label = label.String
		}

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
			decodedEmbedding, err := decodeEmbedding(emb)
			if err != nil {
				return nil, fmt.Errorf("failed to decode embedding for table %q: %w", name, err)
			}
			ts.Embedding = decodedEmbedding
		}
		if hash.Valid {
			ts.SchemaHash = hash.String
		}

		tables = append(tables, ts)
		tableMap[id] = ts
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	// --- Load columns ---
	// Few tables (GetTableByName, top-k search): load only their columns.
	colQuery := `
		SELECT table_id, name, type, not_null, default_value, primary_key, is_foreign_key, ref_table, ref_column, semantic_hint, profile
		FROM columns`
	var colArgs []any
	if len(tableMap) == 0 {
		return []TableSchema{}, nil
	}
	if len(tableMap) <= 200 {
		ph := make([]string, 0, len(tableMap))
		for id := range tableMap {
			ph = append(ph, "?")
			colArgs = append(colArgs, id)
		}
		colQuery += " WHERE table_id IN (" + strings.Join(ph, ",") + ")"
	}
	colQuery += " ORDER BY table_id, id"
	cRows, err := s.DB.Query(colQuery, colArgs...)
	if err != nil {
		return nil, err
	}
	defer cRows.Close()

	for cRows.Next() {
		var tID int64
		var col ColumnData
		var def, refT, refC, sem, prof sql.NullString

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
			&prof,
		); err != nil {
			return nil, err
		}
		if _, ok := tableMap[tID]; !ok {
			continue
		}
		if prof.Valid {
			p, err := decodeProfile(prof.String)
			if err != nil {
				return nil, fmt.Errorf("decode profile of column %q: %w", col.Name, err)
			}
			col.Profile = p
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
	return s.getTablesInternal("SELECT id, name, label, intent, intent_source, intent_confidence, embedding, hash FROM tables ORDER BY name")
}

func (s *SQLiteStore) GetTableByName(tName string) (*TableSchema, error) {
	tables, err := s.getTablesInternal(
		"SELECT id, name, label, intent, intent_source, intent_confidence, embedding, hash FROM tables WHERE name = ? LIMIT 1",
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

	query := "SELECT id, name, label, intent, intent_source, intent_confidence, embedding, hash FROM tables" + whereClause + " ORDER BY name"
	return s.getTablesInternal(query, args...)
}

func (s *SQLiteStore) UpdateIntent(tableName, intent, source string, confidence float64) error {
	_, err := s.DB.Exec("UPDATE tables SET intent = ?, intent_source = ?, intent_confidence = ? WHERE name = ?", intent, source, confidence, tableName)
	return err
}

func (s *SQLiteStore) UpdateTableLabel(tableName, label string) error {
	_, err := s.DB.Exec("UPDATE tables SET label = ? WHERE name = ?", label, tableName)
	return err
}

func (s *SQLiteStore) UpdateColumnHint(tableName, columnName, hint string) error {
	_, err := s.DB.Exec(
		"UPDATE columns SET semantic_hint = ? WHERE table_id IN (SELECT id FROM tables WHERE name = ?) AND name = ?",
		hint,
		tableName,
		columnName,
	)
	return err
}

func (s *SQLiteStore) SaveEmbedding(tableName string, vector []float32) error {
	b, err := encodeEmbedding(vector)
	if err != nil {
		return fmt.Errorf("failed to encode embedding for table %q: %w", tableName, err)
	}

	_, err = s.DB.Exec("UPDATE tables SET embedding = ? WHERE name = ?", b, tableName)
	return err
}

func (s *SQLiteStore) FindRelevantTables(query string, topK int, embedder llm.Client, model string) ([]TableSchema, error) {
	s.Log.Info("generating embedding for semantic search query")
	queryEmb, err := embedder.Embed(model, query)
	if err != nil {
		return nil, fmt.Errorf("failed to generate embedding: %w", err)
	}

	queryEmbeddingBytes, err := encodeEmbedding(queryEmb)
	if err != nil {
		return nil, fmt.Errorf("failed to encode query embedding: %w", err)
	}

	sqlQuery := `
		SELECT id, name, label, intent, intent_source, intent_confidence, embedding, hash 
		FROM tables 
		WHERE vec_distance_cosine(embedding, ?) <= 0.25
		ORDER BY vec_distance_cosine(embedding, ?) 
		LIMIT ?
	`

	tables, err := s.getTablesInternal(sqlQuery, queryEmbeddingBytes, queryEmbeddingBytes, topK)
	if err == nil {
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
			if score >= 0.75 {
				scored = append(scored, scoredTable{Table: t, Score: score})
			}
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

// FindRelevantTablesWithThreshold is like FindRelevantTables but accepts an explicit
// cosine similarity threshold instead of the default 0.75.
func (s *SQLiteStore) FindRelevantTablesWithThreshold(query string, topK int, threshold float32, embedder llm.Client, model string) ([]TableSchema, error) {
	s.Log.Info("generating embedding for semantic search (custom threshold)", "threshold", threshold)
	queryEmb, err := embedder.Embed(model, query)
	if err != nil {
		return nil, fmt.Errorf("failed to generate embedding: %w", err)
	}

	// Attempt sqlite-vec first with distance <= 1-threshold.
	distThreshold := 1.0 - float64(threshold)
	queryEmbeddingBytes, err := encodeEmbedding(queryEmb)
	if err != nil {
		return nil, fmt.Errorf("failed to encode query embedding: %w", err)
	}

	sqlQuery := `
		SELECT id, name, label, intent, intent_source, intent_confidence, embedding, hash
		FROM tables
		WHERE vec_distance_cosine(embedding, ?) <= ?
		ORDER BY vec_distance_cosine(embedding, ?)
		LIMIT ?
	`
	tables, err := s.getTablesInternal(sqlQuery, queryEmbeddingBytes, distThreshold, queryEmbeddingBytes, topK)
	if err == nil {
		return tables, nil
	}

	s.Log.Debug("sqlite-vec unavailable for threshold search, using in-memory fallback", "err", err)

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
			if score >= threshold {
				scored = append(scored, scoredTable{Table: t, Score: score})
			}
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

// SearchTablesByKeyword finds tables whose name, label, or intent contain the keyword.
func (s *SQLiteStore) SearchTablesByKeyword(keyword string) ([]TableSchema, error) {
	if strings.TrimSpace(keyword) == "" {
		return nil, nil
	}
	pattern := "%" + keyword + "%"
	query := `SELECT id, name, label, intent, intent_source, intent_confidence, embedding, hash
		FROM tables
		WHERE name LIKE ? OR label LIKE ? OR intent LIKE ?
		ORDER BY name`
	return s.getTablesInternal(query, pattern, pattern, pattern)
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

func encodeEmbedding(vector []float32) ([]byte, error) {
	if len(vector) == 0 {
		return []byte{}, nil
	}

	b := make([]byte, len(vector)*4)
	for i, v := range vector {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(v))
	}

	return b, nil
}

func decodeEmbedding(data []byte) ([]float32, error) {
	if len(data) == 0 {
		return []float32{}, nil
	}
	if len(data)%4 != 0 {
		return nil, fmt.Errorf("invalid embedding blob length %d: expected multiple of 4", len(data))
	}

	vector := make([]float32, len(data)/4)
	for i := range vector {
		vector[i] = math.Float32frombits(binary.LittleEndian.Uint32(data[i*4:]))
	}

	return vector, nil
}
