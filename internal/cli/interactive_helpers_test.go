package cli

import (
	"errors"
	"strings"
	"testing"

	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/service"
)

type mockTableService struct {
	listFilter          service.Filter
	listTablesResult    []service.Table
	listTablesErr       error
	listTablesCalls     int
	getTableResult      *service.Table
	getTableErr         error
	getTableCalls       int
	getTableName        string
	updateIntentErr     error
	updateIntentCalls   int
	updateMetadataErr   error
	updateMetadataCalls int
	lastMetadataUpdate  service.TableMetadataUpdate
}

func (m *mockTableService) ListTables(filter service.Filter) ([]service.Table, error) {
	m.listTablesCalls++
	m.listFilter = filter
	return m.listTablesResult, m.listTablesErr
}

func (m *mockTableService) GetTable(name string) (*service.Table, error) {
	m.getTableCalls++
	m.getTableName = name
	return m.getTableResult, m.getTableErr
}

func (m *mockTableService) UpdateIntent(name, intent string) error {
	m.updateIntentCalls++
	return m.updateIntentErr
}

func (m *mockTableService) UpdateTableMetadata(update service.TableMetadataUpdate) error {
	m.updateMetadataCalls++
	m.lastMetadataUpdate = update
	return m.updateMetadataErr
}

func TestBuildEditorContent(t *testing.T) {
	table := service.Table{
		TableName: "orders",
		Label:     "Sales Orders",
		Columns: []db.ColumnData{
			{Name: "id", Type: "INTEGER", SemanticHint: "Primary identifier"},
			{Name: "customer_id", Type: "INTEGER", SemanticHint: "Owner customer"},
		},
		Intent: "Tracks purchase orders.",
	}

	content := buildEditorContent(table)

	checks := []string{
		"# Edit Table Metadata",
		"# Only edit values after :",
		"# Do NOT change structure",
		"Label: Sales Orders",
		"Columns:",
		"- id (INTEGER)",
		"hint: Primary identifier",
		"- customer_id (INTEGER)",
		"hint: Owner customer",
		"Intent:",
		"Tracks purchase orders.",
	}

	for _, want := range checks {
		if !strings.Contains(content, want) {
			t.Fatalf("buildEditorContent output missing %q\n--- output ---\n%s", want, content)
		}
	}
}

func TestParseEditorContent(t *testing.T) {
	tests := []struct {
		name       string
		content    string
		wantErr    bool
		wantLabel  string
		wantHints  map[string]string
		wantIntent string
	}{
		{
			name: "valid full input",
			content: `# Edit Table Metadata
# Only edit values after :
# Do NOT change structure

Label: Sales Orders

Columns:
- id (INTEGER)
  hint: Primary identifier
- customer_id (INTEGER)
  hint: Owner customer

Intent:
Tracks purchase orders and lifecycle status.
`,
			wantErr:    false,
			wantLabel:  "Sales Orders",
			wantHints:  map[string]string{"id": "Primary identifier", "customer_id": "Owner customer"},
			wantIntent: "Tracks purchase orders and lifecycle status.",
		},
		{
			name: "missing label",
			content: `Columns:
- id (INTEGER)
  hint: x

Intent:
hello`,
			wantErr: true,
		},
		{
			name: "empty intent allowed",
			content: `Label: x

Columns:
- id (INTEGER)
  hint: x

Intent:
`,
			wantErr:    false,
			wantLabel:  "x",
			wantHints:  map[string]string{"id": "x"},
			wantIntent: "",
		},
		{
			name: "malformed structure hint without column",
			content: `Label: x

Columns:
  hint: something

Intent:
ok`,
			wantErr: true,
		},
		{
			name:       "extra whitespace",
			content:    "\n\nLabel:   Sales Orders   \n\nColumns:\n- id (INTEGER)\n  hint:   Primary identifier   \n\nIntent:\n   A   B   \n",
			wantErr:    false,
			wantLabel:  "Sales Orders",
			wantHints:  map[string]string{"id": "Primary identifier"},
			wantIntent: "A   B",
		},
		{
			name: "partial edits",
			content: `Label: Sales Orders

Columns:
- id (INTEGER)
  hint: 
- customer_id (INTEGER)
  hint: linked customer

Intent:
`,
			wantErr:    false,
			wantLabel:  "Sales Orders",
			wantHints:  map[string]string{"id": "", "customer_id": "linked customer"},
			wantIntent: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseEditorContent(tt.content)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.Label != tt.wantLabel {
				t.Fatalf("label mismatch: got %q want %q", got.Label, tt.wantLabel)
			}
			if got.Intent != tt.wantIntent {
				t.Fatalf("intent mismatch: got %q want %q", got.Intent, tt.wantIntent)
			}
			if len(got.ColumnHints) != len(tt.wantHints) {
				t.Fatalf("hint count mismatch: got %d want %d", len(got.ColumnHints), len(tt.wantHints))
			}
			for k, v := range tt.wantHints {
				if got.ColumnHints[k] != v {
					t.Fatalf("hint mismatch for %s: got %q want %q", k, got.ColumnHints[k], v)
				}
			}
		})
	}
}

func TestApplyUpdates(t *testing.T) {
	baseTable := &service.Table{
		TableName: "orders",
		Label:     "Orders",
		Intent:    "Tracks orders",
		Columns: []db.ColumnData{
			{Name: "id", Type: "INTEGER", SemanticHint: "identifier"},
			{Name: "status", Type: "TEXT", SemanticHint: "current status"},
		},
	}

	tests := []struct {
		name            string
		parsed          ParsedResult
		serviceErr      error
		wantErr         bool
		wantUpdateCalls int
	}{
		{
			name: "label changed",
			parsed: ParsedResult{
				TableName: "orders",
				Label:     "Customer Orders",
				Intent:    "Tracks orders",
				ColumnHints: map[string]string{
					"id":     "identifier",
					"status": "current status",
				},
			},
			wantUpdateCalls: 1,
		},
		{
			name: "intent changed",
			parsed: ParsedResult{
				TableName: "orders",
				Label:     "Orders",
				Intent:    "Tracks customer order lifecycle",
				ColumnHints: map[string]string{
					"id":     "identifier",
					"status": "current status",
				},
			},
			wantUpdateCalls: 1,
		},
		{
			name: "hints changed",
			parsed: ParsedResult{
				TableName: "orders",
				Label:     "Orders",
				Intent:    "Tracks orders",
				ColumnHints: map[string]string{
					"id":     "order id",
					"status": "order state",
				},
			},
			wantUpdateCalls: 1,
		},
		{
			name: "no changes",
			parsed: ParsedResult{
				TableName: "orders",
				Label:     "Orders",
				Intent:    "Tracks orders",
				ColumnHints: map[string]string{
					"id":     "identifier",
					"status": "current status",
				},
			},
			wantUpdateCalls: 0,
		},
		{
			name: "service update error",
			parsed: ParsedResult{
				TableName: "orders",
				Label:     "Customer Orders",
				Intent:    "Tracks orders",
				ColumnHints: map[string]string{
					"id":     "identifier",
					"status": "current status",
				},
			},
			serviceErr:      errors.New("update failed"),
			wantErr:         true,
			wantUpdateCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockSvc := &mockTableService{
				getTableResult:    baseTable,
				updateMetadataErr: tt.serviceErr,
			}

			err := applyUpdates(mockSvc, tt.parsed)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if mockSvc.updateMetadataCalls != tt.wantUpdateCalls {
				t.Fatalf("UpdateTableMetadata calls mismatch: got %d want %d", mockSvc.updateMetadataCalls, tt.wantUpdateCalls)
			}
		})
	}
}

func TestApplyUpdatesValidationErrors(t *testing.T) {
	mockSvc := &mockTableService{
		getTableResult: &service.Table{
			TableName: "orders",
			Columns: []db.ColumnData{
				{Name: "id", SemanticHint: "a"},
				{Name: "status", SemanticHint: "b"},
			},
		},
	}

	tests := []struct {
		name   string
		parsed ParsedResult
	}{
		{
			name: "missing table name",
			parsed: ParsedResult{
				TableName: " ",
			},
		},
		{
			name: "missing hint entry",
			parsed: ParsedResult{
				TableName: "orders",
				ColumnHints: map[string]string{
					"id": "x",
				},
			},
		},
		{
			name: "unknown hint column",
			parsed: ParsedResult{
				TableName: "orders",
				ColumnHints: map[string]string{
					"id":      "x",
					"status":  "y",
					"unknown": "z",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := applyUpdates(mockSvc, tt.parsed)
			if err == nil {
				t.Fatalf("expected validation error, got nil")
			}
		})
	}
}

func TestListCommandWithoutPromptUI(t *testing.T) {
	mockSvc := &mockTableService{
		listTablesResult: []service.Table{{TableName: "users"}},
	}

	origFactory := tableServiceFactory
	origRunner := selectionFlowRunner
	t.Cleanup(func() {
		tableServiceFactory = origFactory
		selectionFlowRunner = origRunner
	})

	tableServiceFactory = func() (service.TableService, error) {
		return mockSvc, nil
	}

	flowCalls := 0
	selectionFlowRunner = func(svc service.TableService, tables []service.Table) error {
		flowCalls++
		if svc != mockSvc {
			t.Fatalf("selection flow received unexpected service instance")
		}
		if len(tables) != 1 || tables[0].TableName != "users" {
			t.Fatalf("selection flow received wrong tables: %+v", tables)
		}
		return nil
	}

	listMissing = false
	listAuto = false
	listManual = false

	cmd := newListCommand()
	cmd.SetArgs([]string{"--missing", "--manual"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("list command failed: %v", err)
	}

	if mockSvc.listTablesCalls != 1 {
		t.Fatalf("expected ListTables call once, got %d", mockSvc.listTablesCalls)
	}
	if !mockSvc.listFilter.MissingIntent || !mockSvc.listFilter.ManualIntent {
		t.Fatalf("unexpected filter values: %+v", mockSvc.listFilter)
	}
	if mockSvc.listFilter.AutoIntent {
		t.Fatalf("unexpected auto filter true: %+v", mockSvc.listFilter)
	}
	if flowCalls != 1 {
		t.Fatalf("expected selection flow once, got %d", flowCalls)
	}
}

func TestSearchCommandWithoutPromptUI(t *testing.T) {
	mockSvc := &mockTableService{
		listTablesResult: []service.Table{{TableName: "orders"}},
	}

	origFactory := tableServiceFactory
	origRunner := selectionFlowRunner
	t.Cleanup(func() {
		tableServiceFactory = origFactory
		selectionFlowRunner = origRunner
	})

	tableServiceFactory = func() (service.TableService, error) {
		return mockSvc, nil
	}

	flowCalls := 0
	selectionFlowRunner = func(svc service.TableService, tables []service.Table) error {
		flowCalls++
		if len(tables) != 1 || tables[0].TableName != "orders" {
			t.Fatalf("unexpected tables in flow: %+v", tables)
		}
		return nil
	}

	cmd := newSearchCommand()
	cmd.SetArgs([]string{"ord"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("search command failed: %v", err)
	}

	if mockSvc.listTablesCalls != 1 {
		t.Fatalf("expected ListTables call once, got %d", mockSvc.listTablesCalls)
	}
	if mockSvc.listFilter.Search != "ord" {
		t.Fatalf("expected search filter ord, got %q", mockSvc.listFilter.Search)
	}
	if flowCalls != 1 {
		t.Fatalf("expected selection flow once, got %d", flowCalls)
	}
}
