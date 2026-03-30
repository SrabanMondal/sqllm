package service

import "github.com/SrabanMondal/text2sql/internal/db"

// Table aliases the existing store schema shape so service and CLI share the same model.
type Table = db.TableSchema

// Filter describes table listing criteria.
type Filter struct {
	MissingIntent bool
	AutoIntent    bool
	ManualIntent  bool
	Search        string
}

// TableMetadataUpdate describes metadata changes submitted from interactive editor.
type TableMetadataUpdate struct {
	TableName   string
	Label       string
	Intent      string
	ColumnHints map[string]string
}

// TableService defines table-focused operations for interactive CLI workflows.
type TableService interface {
	ListTables(filter Filter) ([]Table, error)
	GetTable(name string) (*Table, error)
	UpdateIntent(name, intent string) error
	UpdateTableMetadata(update TableMetadataUpdate) error
}
