package cli

import (
	"strings"
	"testing"

	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/service"
)

func TestRenderTableDetailsContainsExpectedParts(t *testing.T) {
	table := service.Table{
		TableName:        "orders",
		Label:            "Customer Orders",
		Intent:           "Tracks purchases and status transitions",
		IntentSource:     "manual",
		IntentConfidence: 1.0,
		Columns: []db.ColumnData{
			{Name: "id", Type: "INTEGER", PrimaryKey: true},
			{Name: "user_id", Type: "INTEGER", IsForeignKey: true, RefTable: "users", RefColumn: "id"},
		},
	}

	out := RenderTableDetails(table)

	checks := []string{
		"Table: orders",
		"Label: Customer Orders",
		"Intent: Tracks purchases and status transitions",
		"Source: manual",
		"Columns:",
		"- id (INTEGER)",
		"PK",
		"- user_id (INTEGER)",
		"-> users.id",
	}

	for _, c := range checks {
		if !strings.Contains(out, c) {
			t.Fatalf("output missing expected content %q\n--- output ---\n%s", c, out)
		}
	}
}
