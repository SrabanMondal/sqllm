package llm

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
)

func decodeToolArguments(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return map[string]any{}, nil
	}

	var args map[string]any
	if err := json.Unmarshal(raw, &args); err == nil {
		return args, nil
	}

	var argsText string
	if err := json.Unmarshal(raw, &argsText); err == nil {
		trimmed := strings.TrimSpace(argsText)
		if trimmed == "" {
			return map[string]any{}, nil
		}
		if err := json.Unmarshal([]byte(trimmed), &args); err == nil {
			return args, nil
		}
		return nil, fmt.Errorf("tool arguments string is not valid JSON object")
	}

	return nil, fmt.Errorf("unsupported tool arguments format")
}

func resolveHTTPClient(client *http.Client) *http.Client {
	if client == nil {
		return http.DefaultClient
	}
	return client
}

func resolveLogger(log *slog.Logger) *slog.Logger {
	if log == nil {
		return slog.Default()
	}
	return log
}
