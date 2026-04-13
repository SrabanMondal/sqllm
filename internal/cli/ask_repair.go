package cli

import (
	"database/sql"
	"fmt"
	"log/slog"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/llm"
)

const maxSQLRepairAttempts = 3

func repairSQLIfNeeded(
	client llm.Client,
	db *sql.DB,
	dbType string,
	originalQuery string,
	sqlText string,
	log *slog.Logger,
) (string, error) {
	if log == nil {
		log = slog.Default()
	}
	repairedSQL := strings.TrimSpace(sqlText)

	for attempt := 0; attempt <= maxSQLRepairAttempts; attempt++ {
		err := runExplain(db, dbType, repairedSQL)
		if err == nil {
			if attempt > 0 {
				log.Info("sql repaired successfully", "repair_attempts", attempt)
			}
			return repairedSQL, nil
		}

		if attempt == maxSQLRepairAttempts {
			return "", fmt.Errorf("query validation failed after %d repair attempts: %w", maxSQLRepairAttempts, err)
		}

		log.Warn(
			"EXPLAIN failed; attempting SQL repair",
			"attempt",
			attempt+1,
			"max_attempts",
			maxSQLRepairAttempts,
			"error",
			err,
		)

		repairPrompt := buildRepairPrompt(
			originalQuery,
			repairedSQL,
			fmt.Errorf("database_type=%s; explain_error=%w", dbType, err),
		)

		resp, genErr := client.GenerateWithRetry("", repairPrompt)
		if genErr != nil {
			return "", fmt.Errorf("sql repair generation failed at attempt %d: %w", attempt+1, genErr)
		}

		candidate := strings.TrimSpace(resp.Content)
		if candidate == "" {
			return "", fmt.Errorf("sql repair generation returned empty SQL at attempt %d", attempt+1)
		}

		if err := isSafeQuery(candidate); err != nil {
			return "", fmt.Errorf("sql repair produced unsafe SQL at attempt %d: %w", attempt+1, err)
		}

		log.Info("generated repaired SQL candidate", "attempt", attempt+1)
		repairedSQL = candidate
	}

	return "", fmt.Errorf("query validation failed after %d repair attempts", maxSQLRepairAttempts)
}

func buildRepairPrompt(originalQuery string, sqlText string, explainErr error) string {
	var b strings.Builder
	b.WriteString("Original natural language query:\n")
	b.WriteString(strings.TrimSpace(originalQuery))
	b.WriteString("\n\nGenerated SQL:\n")
	b.WriteString(strings.TrimSpace(sqlText))
	b.WriteString("\n\nEXPLAIN error:\n")
	if explainErr != nil {
		b.WriteString(strings.TrimSpace(explainErr.Error()))
	} else {
		b.WriteString("(none)")
	}
	b.WriteString("\n\nReturn only corrected SQL. Keep the intent unchanged.")
	return b.String()
}
