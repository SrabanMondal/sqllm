package cli

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/service"
	"github.com/SrabanMondal/text2sql/pkg/logger"
	"github.com/manifoldco/promptui"
)

// ParsedResult captures editable metadata fields parsed from editor content.
type ParsedResult struct {
	TableName   string
	Label       string
	Intent      string
	ColumnHints map[string]string
}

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
	if err := tmp.Close(); err != nil {
		return "", err
	}

	cmd := exec.Command(editor, tmp.Name())
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return "", err
	}

	b, err := os.ReadFile(tmp.Name())
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(b)), nil
}

func getTableService() (service.TableService, error) {
	return service.NewSQLiteTableService(logger.New(true))
}

func runTableSelectionFlow(svc service.TableService, tables []service.Table) error {
	log := logger.New(true)

	if len(tables) == 0 {
		fmt.Println("No tables found matching criteria.")
		return nil
	}

	for {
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
			if err == promptui.ErrInterrupt || err == promptui.ErrEOF {
				return nil
			}
			return err
		}

		selected := tables[idx]
		fmt.Printf("\n%s\n", RenderTableDetails(selected))

		actionPrompt := promptui.Select{
			Label: "Action",
			Items: []string{"Edit metadata", "Back to list"},
		}
		_, action, err := actionPrompt.Run()
		if err != nil {
			if err == promptui.ErrInterrupt || err == promptui.ErrEOF {
				continue
			}
			return err
		}

		if action == "Back to list" {
			continue
		}

		log.Info("edit started", "table", selected.TableName)
		editorContent := buildEditorContent(selected)
		editedContent, err := openEditor(editorContent)
		if err != nil {
			return fmt.Errorf("editor failed: %w", err)
		}

		parsed, err := parseEditorContent(editedContent)
		if err != nil {
			log.Error("parsing error", "table", selected.TableName, "error", err)
			return err
		}
		parsed.TableName = selected.TableName

		labelChanged := strings.TrimSpace(parsed.Label) != strings.TrimSpace(selected.Label)
		intentChanged := strings.TrimSpace(parsed.Intent) != strings.TrimSpace(selected.Intent)
		hintsChanged := 0
		for _, col := range selected.Columns {
			if strings.TrimSpace(parsed.ColumnHints[col.Name]) != strings.TrimSpace(col.SemanticHint) {
				hintsChanged++
			}
		}

		if !labelChanged && !intentChanged && hintsChanged == 0 {
			fmt.Println("No changes made.")
			continue
		}

		log.Info(
			"fields changed",
			"table",
			selected.TableName,
			"label",
			labelChanged,
			"intent",
			intentChanged,
			"hints",
			hintsChanged,
		)

		if err := applyUpdates(svc, parsed); err != nil {
			return fmt.Errorf("failed to save metadata: %w", err)
		}
		fmt.Println("Metadata updated successfully.")
		log.Info("edit success", "table", selected.TableName)

		updated, err := svc.GetTable(selected.TableName)
		if err != nil {
			return err
		}
		if updated != nil {
			tables[idx] = *updated
		}
	}
}

func buildEditorContent(table service.Table) string {
	var b strings.Builder
	b.WriteString("# Edit Table Metadata\n")
	b.WriteString("# Only edit values after :\n")
	b.WriteString("# Do NOT change structure\n\n")
	_, _ = fmt.Fprintf(&b, "Label: %s\n\n", table.Label)
	b.WriteString("Columns:\n")
	for _, col := range table.Columns {
		_, _ = fmt.Fprintf(&b, "- %s (%s)\n", col.Name, col.Type)
		_, _ = fmt.Fprintf(&b, "  hint: %s\n", col.SemanticHint)
	}
	b.WriteString("\nIntent:\n")
	b.WriteString(table.Intent)
	b.WriteString("\n")

	return b.String()
}

func parseEditorContent(content string) (ParsedResult, error) {
	result := ParsedResult{ColumnHints: map[string]string{}}
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")

	inColumns := false
	inIntent := false
	currentColumn := ""
	foundLabel := false
	foundIntentHeader := false
	intentLines := make([]string, 0)

	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		lower := strings.ToLower(line)

		if inIntent {
			intentLines = append(intentLines, strings.TrimSpace(rawLine))
			continue
		}

		if strings.HasPrefix(line, "#") || line == "" {
			continue
		}

		if strings.HasPrefix(lower, "label:") {
			result.Label = strings.TrimSpace(line[len("Label:"):])
			foundLabel = true
			inColumns = false
			continue
		}

		if lower == "columns:" {
			inColumns = true
			currentColumn = ""
			continue
		}

		if strings.HasPrefix(lower, "intent:") {
			foundIntentHeader = true
			inColumns = false
			inIntent = true
			intentValue := strings.TrimSpace(line[len("Intent:"):])
			if intentValue != "" {
				intentLines = append(intentLines, intentValue)
			}
			continue
		}

		if inColumns && strings.HasPrefix(line, "-") {
			colText := strings.TrimSpace(strings.TrimPrefix(line, "-"))
			if idx := strings.Index(colText, "("); idx != -1 {
				colText = strings.TrimSpace(colText[:idx])
			}
			if colText == "" {
				return ParsedResult{}, fmt.Errorf("failed to parse column line: %q", rawLine)
			}
			currentColumn = colText
			continue
		}

		if inColumns && strings.HasPrefix(lower, "hint:") {
			if currentColumn == "" {
				return ParsedResult{}, fmt.Errorf("hint found without preceding column")
			}
			hintValue := strings.TrimSpace(line[len("hint:"):])
			result.ColumnHints[currentColumn] = hintValue
		}
	}

	if !foundLabel {
		return ParsedResult{}, fmt.Errorf("missing Label section")
	}
	if !foundIntentHeader {
		return ParsedResult{}, fmt.Errorf("missing Intent section")
	}

	result.Intent = strings.TrimSpace(strings.Join(intentLines, "\n"))
	return result, nil
}

func applyUpdates(svc service.TableService, parsedResult ParsedResult) error {
	if strings.TrimSpace(parsedResult.TableName) == "" {
		return fmt.Errorf("missing table name for metadata update")
	}

	table, err := svc.GetTable(parsedResult.TableName)
	if err != nil {
		return err
	}
	if table == nil {
		return fmt.Errorf("table %s not found", parsedResult.TableName)
	}

	if len(parsedResult.ColumnHints) != len(table.Columns) {
		return fmt.Errorf("invalid hint count: expected %d, got %d", len(table.Columns), len(parsedResult.ColumnHints))
	}

	normalizedHints := make(map[string]string, len(table.Columns))
	hintsChanged := false
	for _, col := range table.Columns {
		hintValue, ok := parsedResult.ColumnHints[col.Name]
		if !ok {
			return fmt.Errorf("missing hint for column %s", col.Name)
		}
		normalizedHint := strings.TrimSpace(hintValue)
		normalizedHints[col.Name] = normalizedHint
		if normalizedHint != strings.TrimSpace(col.SemanticHint) {
			hintsChanged = true
		}
	}

	for colName := range parsedResult.ColumnHints {
		found := false
		for _, col := range table.Columns {
			if col.Name == colName {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("unknown column %s in editor content", colName)
		}
	}

	normalizedLabel := strings.TrimSpace(parsedResult.Label)
	normalizedIntent := strings.TrimSpace(parsedResult.Intent)
	if normalizedLabel == strings.TrimSpace(table.Label) && normalizedIntent == strings.TrimSpace(table.Intent) && !hintsChanged {
		return nil
	}

	update := service.TableMetadataUpdate{
		TableName:   parsedResult.TableName,
		Label:       normalizedLabel,
		Intent:      normalizedIntent,
		ColumnHints: normalizedHints,
	}

	return svc.UpdateTableMetadata(update)
}
