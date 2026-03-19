// Package db provides schema extraction and local storage primitives.
// This file exists in internal/db to define contracts for reading schema metadata from target databases.
package db

import "log/slog"

// ForeignKey describes one directed relationship between two table columns.
type ForeignKey struct {
	FromTable  string
	FromColumn string
	ToTable    string
	ToColumn   string
}

// SchemaExtractor abstracts metadata extraction from a target SQL database.
type SchemaExtractor interface {
	ExtractDDL() (map[string]string, error)
	ExtractForeignKeys() ([]ForeignKey, error)
}

// StubExtractor is a mock implementation of SchemaExtractor for Phase 1.
type StubExtractor struct {
	Log *slog.Logger
}

// ExtractDDL returns mock DDL strings.
func (s *StubExtractor) ExtractDDL() (map[string]string, error) {
	s.Log.Info("extracting schema (stub)")
	return map[string]string{
		"users": "CREATE TABLE users (id INT PRIMARY KEY, name TEXT);",
	}, nil
}

// ExtractForeignKeys returns mock foreign keys.
func (s *StubExtractor) ExtractForeignKeys() ([]ForeignKey, error) {
	s.Log.Info("extracting foreign keys (stub)")
	return []ForeignKey{}, nil
}
