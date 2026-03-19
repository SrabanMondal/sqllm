// Package db encapsulates local SQLite and vector index behavior.
// This file exists in internal/db to keep sqlite-vss persistence details away from CLI and graph logic.
package db

import "log/slog"

// NodeRecord is the storage projection for one schema node.
type NodeRecord struct {
	ID        int64
	TableName string
	DDL       string
	Intent    string
}

// VectorStore describes minimal operations needed by scan and ask workflows.
type VectorStore interface {
	InitSchema() error
	InsertGraph(nodes []NodeRecord, edges []ForeignKey, embeddings map[int64][]float32) error
	SearchByEmbedding(vector []float32, limit int) ([]NodeRecord, error)
}

// StubVectorStore is a mock implementation of VectorStore for Phase 1.
type StubVectorStore struct {
	Log *slog.Logger
}

// InitSchema mock.
func (s *StubVectorStore) InitSchema() error {
	s.Log.Info("initializing sqlite schema (stub)")
	return nil
}

// InsertGraph mock.
func (s *StubVectorStore) InsertGraph(nodes []NodeRecord, edges []ForeignKey, embeddings map[int64][]float32) error {
	s.Log.Info("storing in sqlite (stub)", "nodes", len(nodes))
	return nil
}

// SearchByEmbedding mock.
func (s *StubVectorStore) SearchByEmbedding(vector []float32, limit int) ([]NodeRecord, error) {
	s.Log.Info("performing vector search (stub)")
	return []NodeRecord{
		{
			ID:1, 
			TableName: "users", 
			DDL: "CREATE TABLE users (id INT PRIMARY KEY, name TEXT);",
			Intent: "Table storing user names",
		},
	}, nil
}
