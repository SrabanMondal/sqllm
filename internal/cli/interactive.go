package cli

import (
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/pkg/logger"
	"github.com/manifoldco/promptui"
	"github.com/spf13/cobra"
)

var listMissing, listAuto, listManual bool
var listSearch string

func openEditor(initial string) (string, error) {
	editor := os.Getenv("EDITOR")
	if editor == "" {
		if runtime.GOOS == "windows" {
			editor = "notepad"
		} else {
			editor = "vim"
		}
	}
	tmp, err := os.CreateTemp("", "sqllm-intent-*.txt")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(initial); err != nil {
		return "", err
	}
	tmp.Close()

	cmd := exec.Command(editor, tmp.Name())
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return "", err
	}
	b, err := os.ReadFile(tmp.Name())
	return strings.TrimSpace(string(b)), err
}

func getStore() (*db.SQLiteStore, *sql.DB, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, nil, err
	}
	storePath := filepath.Join(home, ".sqllm", "schema.db")
	storeDB, err := sql.Open("sqlite3", storePath)
	if err != nil {
		return nil, nil, err
	}
	return db.NewSQLiteStore(storeDB, logger.New(true)), storeDB, nil
}

func newListCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List schema tables interactively",
		RunE: func(_ *cobra.Command, _ []string) error {
			store, dbConn, err := getStore()
			if err != nil {
				return err
			}
			defer dbConn.Close()

			tables, err := store.GetTablesByFilter(listMissing, listAuto, listManual, listSearch)
			if err != nil {
				return err
			}

			if len(tables) == 0 {
				fmt.Println("No tables found matching criteria.")
				return nil
			}

			var items []string
			for _, t := range tables {
				src := t.IntentSource
				if src == "" {
					src = "missing"
				}
				items = append(items, fmt.Sprintf("%-20s [%s]", t.TableName, src))
			}

			prompt := promptui.Select{
				Label: "Tables (Select to view)",
				Items: tables,
				Templates: &promptui.SelectTemplates{
					Label:    "{{ . }}",
					Active:   "▶ {{ .TableName | cyan }}",
					Inactive: "  {{ .TableName }}",
					Selected: "\nSelected: {{ .TableName | green }}\n",
				},
			}
		    idx, _, err := prompt.Run()
			if err != nil {
				return err
			}

			t := tables[idx]
			//fmt.Print("\033[H\033[2J")
			fmt.Printf("\nTable: %s\n", t.TableName)
			fmt.Printf("Intent: %s\nSource: %s (%.2f)\nColumns:\n", t.Intent, t.IntentSource, t.IntentConfidence)
			for _, c := range t.Columns {
				fmt.Printf("  - %s (%s)", c.Name, c.Type)
				if c.PrimaryKey {
					fmt.Print(" PK")
				}
				if c.IsForeignKey {
					fmt.Printf(" -> %s.%s", c.RefTable, c.RefColumn)
				}
				fmt.Println()
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&listMissing, "missing", false, "Show tables with missing intent")
	cmd.Flags().BoolVar(&listAuto, "auto", false, "Show tables with auto intent")
	cmd.Flags().BoolVar(&listManual, "manual", false, "Show tables with manual intent")
	cmd.Flags().StringVar(&listSearch, "search", "", "Prefix search table names")
	return cmd
}

func newShowCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "show [table]",
		Short: "Display details for a specific table",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			store, dbConn, err := getStore()
			if err != nil {
				return err
			}
			defer dbConn.Close()

			tName := args[0]
			tables, err := store.GetTables()
			if err != nil {
				return err
			}

			for _, t := range tables {
				if t.TableName == tName {
					fmt.Printf("Table: %s\n", t.TableName)
					fmt.Printf("Intent: %s\nSource: %s (%.2f)\nColumns:\n", t.Intent, t.IntentSource, t.IntentConfidence)
					for _, c := range t.Columns {
						fmt.Printf("  - %s (%s)", c.Name, c.Type)
						if c.PrimaryKey {
							fmt.Print(" PK")
						}
						if c.IsForeignKey {
							fmt.Printf(" -> %s.%s", c.RefTable, c.RefColumn)
						}
						fmt.Println()
					}
					return nil
				}
			}
			return fmt.Errorf("table %s not found", tName)
		},
	}
}

func newEditCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "edit [table]",
		Short: "Edit intent manually using system editor",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			store, dbConn, err := getStore()
			if err != nil {
				return err
			}
			defer dbConn.Close()

			tName := args[0]
			tables, err := store.GetTables()
			if err != nil {
				return err
			}

			var existing string
			found := false
			for _, t := range tables {
				if t.TableName == tName {
					existing = t.Intent
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("table %s not found", tName)
			}

			newIntent, err := openEditor(existing)
			if err != nil {
				return fmt.Errorf("editor failed: %w", err)
			}

			if newIntent != existing {
				if err := store.UpdateIntent(tName, newIntent, "manual", 1.0); err != nil {
					return fmt.Errorf("failed to save intent: %w", err)
				}
				fmt.Println("Intent updated successfully.")
			} else {
				fmt.Println("No changes made.")
			}

			return nil
		},
	}
}

func newExportCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "export",
		Short: "Export SQLite db to JSON (stub)",
		RunE: func(_ *cobra.Command, _ []string) error {
			fmt.Println("export command stubbed for future implementation")
			return nil
		},
	}
}

func newImportCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "import",
		Short: "Import JSON to SQLite db (stub)",
		RunE: func(_ *cobra.Command, _ []string) error {
			fmt.Println("import command stubbed for future implementation")
			return nil
		},
	}
}
