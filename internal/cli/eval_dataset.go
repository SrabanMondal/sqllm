package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// EvalCase describes one evaluation query case.
type EvalCase struct {
	ID             string   `json:"id"`
	Question       string   `json:"question"`
	ExpectedSQL    string   `json:"expected_sql,omitempty"`
	RequiredTables []string `json:"required_tables,omitempty"`
}

// EvalDataset is a minimal dataset container designed for extension.
type EvalDataset struct {
	Name  string     `json:"name,omitempty"`
	Cases []EvalCase `json:"cases"`
}

// LoadEvalDataset loads eval dataset JSON from disk.
// Supported shapes:
// 1) {"name":"...", "cases":[...]}
// 2) [...] (array of cases)
func LoadEvalDataset(path string) (*EvalDataset, error) {
	payload, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read dataset file: %w", err)
	}

	var wrapped EvalDataset
	if err := json.Unmarshal(payload, &wrapped); err == nil && len(wrapped.Cases) > 0 {
		normalizeEvalCases(wrapped.Cases)
		if err := validateEvalCases(wrapped.Cases); err != nil {
			return nil, err
		}
		return &wrapped, nil
	}

	var flat []EvalCase
	if err := json.Unmarshal(payload, &flat); err != nil {
		return nil, fmt.Errorf("failed to parse dataset JSON: %w", err)
	}

	normalizeEvalCases(flat)
	if err := validateEvalCases(flat); err != nil {
		return nil, err
	}

	return &EvalDataset{Cases: flat}, nil
}

func normalizeEvalCases(cases []EvalCase) {
	for i := range cases {
		cases[i].ID = strings.TrimSpace(cases[i].ID)
		cases[i].Question = strings.TrimSpace(cases[i].Question)
		if cases[i].ID == "" {
			cases[i].ID = fmt.Sprintf("q_%03d", i+1)
		}
	}
}

func validateEvalCases(cases []EvalCase) error {
	if len(cases) == 0 {
		return fmt.Errorf("dataset contains no cases")
	}

	seen := make(map[string]struct{}, len(cases))
	for _, c := range cases {
		if strings.TrimSpace(c.Question) == "" {
			return fmt.Errorf("dataset case %q has empty question", c.ID)
		}
		if _, exists := seen[c.ID]; exists {
			return fmt.Errorf("dataset contains duplicate case id %q", c.ID)
		}
		seen[c.ID] = struct{}{}
	}
	return nil
}
