package cli

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/pkg/logger"
	"github.com/spf13/cobra"

	_ "github.com/lib/pq"
	_ "github.com/mattn/go-sqlite3"
)

func newScanCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "scan",
		Short: "Extract schema and build local graph index",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}

			log := logger.New(true)
			log.Info("starting scan pipeline")

			driver := "sqlite3"
			if strings.HasPrefix(cfg.DatabaseURL, "postgres://") || strings.HasPrefix(cfg.DatabaseURL, "postgresql://") {
				driver = "postgres"
			}

			targetDB, err := sql.Open(driver, cfg.DatabaseURL)
			if err != nil {
				return fmt.Errorf("failed to open database: %w", err)
			}
			defer targetDB.Close()

			home, err := os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("failed to get user home dir: %w", err)
			}
			err = os.MkdirAll(filepath.Join(home, ".sqllm"), 0755)
			if err != nil {
				return fmt.Errorf("failed to create config directory: %w", err)
			}
			storePath := filepath.Join(home, ".sqllm", "schema.db")
			
			storeDB, err := sql.Open("sqlite3", storePath)
			if err != nil {
				return fmt.Errorf("failed to open schema store: %w", err)
			}
			defer storeDB.Close()

			store := db.NewSQLiteStore(storeDB, log)
			if err := store.InitSchema(); err != nil {
				return fmt.Errorf("failed to initialize schema store: %w", err)
			}

			ext := &db.DBExtractor{DB: targetDB, Driver: driver, Log: log}

			schemas, err := ext.ExtractSchema()
			// fmt.Printf("Extracted %d tables\n", len(schemas))
			// fmt.Printf("Tables: %v\n", schemas)
			if err != nil {
				return fmt.Errorf("failed to extract schema: %w", err)
			}

			if err := store.SaveTables(schemas); err != nil {
				return fmt.Errorf("failed to save schema tables: %w", err)
			}

			log.Info("scan completed successfully", "tables", len(schemas))
			return nil
		},
	}
}
