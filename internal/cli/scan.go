package cli

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/db"
	runtimecfg "github.com/SrabanMondal/text2sql/internal/runtime"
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
			profile, err := config.LoadActiveProfile()
			if err != nil {
				return err
			}

			rt, err := runtimecfg.ResolveRuntime(profile)
			if err != nil {
				return fmt.Errorf("failed to resolve runtime from active profile: %w", err)
			}

			log := logger.New(true)
			log.Info("starting scan pipeline")

			driver := "sqlite3"
			if strings.HasPrefix(rt.DatabaseURL, "postgres://") || strings.HasPrefix(rt.DatabaseURL, "postgresql://") {
				driver = "postgres"
			}

			targetDB, err := sql.Open(driver, rt.DatabaseURL)
			if err != nil {
				return fmt.Errorf("failed to open database: %w", err)
			}
			defer targetDB.Close()

			storeDB, err := sql.Open("sqlite3", rt.MetadataPath)
			if err != nil {
				return fmt.Errorf("failed to open schema store: %w", err)
			}
			defer storeDB.Close()

			store := db.NewSQLiteStore(storeDB, log)
			if err := store.InitSchema(); err != nil {
				return fmt.Errorf("failed to initialize schema store: %w", err)
			}

			existingTables, err := store.GetTables()
			if err != nil {
				return fmt.Errorf("failed to load existing schema tables: %w", err)
			}

			ext := &db.DBExtractor{DB: targetDB, Driver: driver, Log: log}

			scanResult, err := ext.ExtractSchemaIncremental(existingTables)
			if err != nil {
				return fmt.Errorf("failed to extract schema: %w", err)
			}

			extractedSet := make(map[string]struct{}, len(scanResult.CurrentTableSet))
			for _, tableName := range scanResult.CurrentTableSet {
				extractedSet[tableName] = struct{}{}
			}

			deletedTables := 0
			for _, existingTable := range existingTables {
				if _, stillExists := extractedSet[existingTable.TableName]; stillExists {
					continue
				}

				if err := store.DeleteTable(existingTable.TableName); err != nil {
					return fmt.Errorf("failed to delete removed table %q: %w", existingTable.TableName, err)
				}
				deletedTables++
			}

			if err := store.SaveTables(scanResult.ChangedTables); err != nil {
				return fmt.Errorf("failed to save changed schema tables: %w", err)
			}

			log.Info(
				"scan completed successfully",
				"total_tables_in_db",
				scanResult.TotalTables,
				"unchanged_tables",
				scanResult.UnchangedTables,
				"updated_tables",
				scanResult.UpdatedTables,
				"new_tables",
				scanResult.NewTables,
				"deleted_tables",
				deletedTables,
			)
			return nil
		},
	}
}
