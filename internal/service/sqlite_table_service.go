package service

import (
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/llm"

	_ "github.com/mattn/go-sqlite3"
)

type sqliteTableService struct {
	storePath string
	log       *slog.Logger
}

// NewSQLiteTableService creates a service bound to ~/.sqllm/schema.db.
func NewSQLiteTableService(log *slog.Logger) (TableService, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("failed to resolve user home dir: %w", err)
	}

	return &sqliteTableService{
		storePath: filepath.Join(home, ".sqllm", "schema.db"),
		log:       log,
	}, nil
}

func (s *sqliteTableService) ListTables(filter Filter) ([]Table, error) {
	var tables []Table
	err := s.withStore(func(store *db.SQLiteStore) error {
		result, err := store.GetTablesByFilter(filter.MissingIntent, filter.AutoIntent, filter.ManualIntent, filter.Search)
		if err != nil {
			return err
		}
		tables = result
		return nil
	})
	if err != nil {
		return nil, err
	}

	return tables, nil
}

func (s *sqliteTableService) GetTable(name string) (*Table, error) {
	var table *Table
	err := s.withStore(func(store *db.SQLiteStore) error {
		result, err := store.GetTableByName(name)
		if err != nil {
			return err
		}
		table = result
		return nil
	})
	if err != nil {
		return nil, err
	}

	return table, nil
}

func (s *sqliteTableService) UpdateIntent(name, intent string) error {
	return s.withStore(func(store *db.SQLiteStore) error {
		table, err := store.GetTableByName(name)
		if err != nil {
			return err
		}
		if table == nil {
			return fmt.Errorf("table %s not found", name)
		}

		return store.UpdateIntent(name, intent, "manual", 1.0)
	})
}

func (s *sqliteTableService) UpdateTableMetadata(update TableMetadataUpdate) error {
	return s.withStore(func(store *db.SQLiteStore) error {
		table, err := store.GetTableByName(update.TableName)
		if err != nil {
			return err
		}
		if table == nil {
			return fmt.Errorf("table %s not found", update.TableName)
		}

		normalizedLabel := strings.TrimSpace(update.Label)
		normalizedIntent := strings.TrimSpace(update.Intent)

		if strings.TrimSpace(table.Label) != normalizedLabel {
			if err := store.UpdateTableLabel(update.TableName, normalizedLabel); err != nil {
				return err
			}
		}

		for columnName, hint := range update.ColumnHints {
			hasColumn := false
			for _, col := range table.Columns {
				if col.Name == columnName {
					hasColumn = true
					if strings.TrimSpace(col.SemanticHint) != strings.TrimSpace(hint) {
						if err := store.UpdateColumnHint(update.TableName, columnName, strings.TrimSpace(hint)); err != nil {
							return err
						}
					}
					break
				}
			}

			if !hasColumn {
				return fmt.Errorf("column %s not found on table %s", columnName, update.TableName)
			}
		}

		if strings.TrimSpace(table.Intent) == normalizedIntent {
			return nil
		}

		if err := store.UpdateIntent(update.TableName, normalizedIntent, "manual", 1.0); err != nil {
			return err
		}

		cfg, err := config.Load()
		if err != nil {
			return fmt.Errorf("failed to load config for embedding generation: %w", err)
		}

		llmClient := &llm.OllamaClient{
			BaseURL:    cfg.OllamaBaseURL,
			Log:        s.log,
			HTTPClient: &http.Client{Timeout: 180 * time.Second},
		}

		embedding, err := llmClient.Embed(cfg.Models.Embedding, normalizedIntent)
		if err != nil {
			return fmt.Errorf("failed to generate embedding for table %s: %w", update.TableName, err)
		}

		if err := store.SaveEmbedding(update.TableName, embedding); err != nil {
			return err
		}

		return nil
	})
}

func (s *sqliteTableService) withStore(fn func(store *db.SQLiteStore) error) error {
	conn, err := sql.Open("sqlite3", s.storePath)
	if err != nil {
		return fmt.Errorf("failed to open schema store: %w", err)
	}
	defer conn.Close()

	store := db.NewSQLiteStore(conn, s.log)
	return fn(store)
}
