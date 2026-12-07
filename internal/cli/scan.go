package cli

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/profile"
	runtimecfg "github.com/SrabanMondal/text2sql/internal/runtime"
	"github.com/SrabanMondal/text2sql/pkg/logger"
	"github.com/spf13/cobra"

	_ "github.com/lib/pq"
)

func newScanCommand() *cobra.Command {
	var privacyFlag string
	cmd := &cobra.Command{
		Use:   "scan",
		Short: "Extract schema and build local graph index",
		Long: `Extracts the schema of the profile's database into the local metadata store and
profiles each new or changed table's columns from a sample of at most 20,000
rows (NULL and blank shares, distinct counts, ranges, frequent values).

--privacy (or the profile's privacy: setting) decides what the profiles may
hold: samples (default; personal-looking columns masked), shape (counts and
numeric/date ranges only) or schema (no profiles). Changing the mode
re-profiles every table.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			profileCfg, err := config.LoadActiveProfile()
			if err != nil {
				return err
			}

			rt, err := runtimecfg.ResolveRuntime(profileCfg)
			if err != nil {
				return fmt.Errorf("failed to resolve runtime from active profile: %w", err)
			}
			privacy := rt.Privacy
			if strings.TrimSpace(privacyFlag) != "" {
				if privacy, err = db.ParsePrivacy(privacyFlag); err != nil {
					return err
				}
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

			// Changed tables were saved without profiles; unchanged ones need
			// new profiles only when the privacy mode changed.
			profiled, err := ensureProfiles(context.Background(), store, targetDB, driver, privacy, log)
			if err != nil {
				return err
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
				"profiled_tables",
				profiled,
				"privacy",
				privacy,
			)
			return nil
		},
	}
	cmd.Flags().StringVar(&privacyFlag, "privacy", "", "Column profile privacy mode: samples, shape, schema or samples-unmasked (public data only; default: the profile's privacy setting, else samples)")
	return cmd
}

// ensureProfiles profiles every stored table that has no profiles yet or has
// profiles made with another privacy mode, reading the target database, and
// saves them. It never touches embeddings, intents or hints. It returns the
// number of tables profiled.
func ensureProfiles(ctx context.Context, store *db.SQLiteStore, targetDB *sql.DB, driver, privacy string, log *slog.Logger) (int, error) {
	need, err := store.TablesNeedingProfiles(privacy)
	if err != nil {
		return 0, fmt.Errorf("check column profiles: %w", err)
	}
	if len(need) == 0 {
		return 0, nil
	}
	all, err := store.GetTables()
	if err != nil {
		return 0, fmt.Errorf("load tables to profile: %w", err)
	}
	wanted := make(map[string]bool, len(need))
	for _, n := range need {
		wanted[n] = true
	}
	tables := make([]db.TableSchema, 0, len(need))
	for _, t := range all {
		if wanted[t.TableName] {
			tables = append(tables, t)
		}
	}

	start := time.Now()
	log.Info("profiling columns", "tables", len(tables), "privacy", privacy)
	profiles, err := profile.Tables(ctx, targetDB, tables, profile.Options{Privacy: privacy, Driver: driver, Log: log}, nil)
	if err != nil {
		return 0, fmt.Errorf("profile columns: %w", err)
	}
	if err := store.SaveProfiles(profiles); err != nil {
		return 0, fmt.Errorf("save column profiles: %w", err)
	}
	log.Info("profiled columns", "tables", len(profiles), "seconds", time.Since(start).Seconds())
	return len(profiles), nil
}
