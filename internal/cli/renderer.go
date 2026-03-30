package cli

import (
	"fmt"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/service"
)

// RenderTableDetails formats one table into a readable detail block.
func RenderTableDetails(t service.Table) string {
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "Table: %s\n", t.TableName)
	_, _ = fmt.Fprintf(&b, "Label: %s\n", t.Label)
	_, _ = fmt.Fprintf(&b, "Intent: %s\n", t.Intent)
	_, _ = fmt.Fprintf(&b, "Source: %s (%.2f)\n", t.IntentSource, t.IntentConfidence)
	b.WriteString("Columns:\n")
	for _, c := range t.Columns {
		_, _ = fmt.Fprintf(&b, "  - %s (%s)", c.Name, c.Type)
		if c.PrimaryKey {
			b.WriteString(" PK")
		}
		if c.IsForeignKey {
			_, _ = fmt.Fprintf(&b, " -> %s.%s", c.RefTable, c.RefColumn)
		}
		b.WriteString("\n")
	}

	return b.String()
}
