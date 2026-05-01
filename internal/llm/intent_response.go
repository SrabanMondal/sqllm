package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var jsonObjectPattern = regexp.MustCompile(`(?s)\{.*\}`)

type intentPayload struct {
	Intent    *string  `json:"intent"`
	ConfScore *float64 `json:"conf_score"`
}

func parseIntentResponse(responseText string) (string, float64, error) {
	trimmed := strings.TrimSpace(responseText)
	if trimmed == "" {
		return "", 0, errors.New("LLM intent response is empty")
	}

	parsed, err := parseStructuredIntentResponse(trimmed)
	if err == nil {
		return parsed.Intent, parsed.Confidence, nil
	}

	return trimmed, 0.5, nil
}

func parseStructuredIntentResponse(responseText string) (struct {
	Intent     string
	Confidence float64
}, error) {
	candidate := strings.TrimSpace(responseText)
	candidate = strings.TrimPrefix(candidate, "```json")
	candidate = strings.TrimPrefix(candidate, "```")
	candidate = strings.TrimSuffix(candidate, "```")
	candidate = strings.TrimSpace(candidate)

	if !strings.HasPrefix(candidate, "{") || !strings.HasSuffix(candidate, "}") {
		match := jsonObjectPattern.FindString(candidate)
		if match == "" {
			return struct {
				Intent     string
				Confidence float64
			}{}, fmt.Errorf("response is not structured JSON")
		}
		candidate = match
	}

	var payload intentPayload
	if err := json.Unmarshal([]byte(candidate), &payload); err != nil {
		return struct {
			Intent     string
			Confidence float64
		}{}, err
	}
	if payload.Intent == nil || strings.TrimSpace(*payload.Intent) == "" {
		return struct {
			Intent     string
			Confidence float64
		}{}, errors.New("LLM intent response is missing field intent")
	}
	if payload.ConfScore == nil {
		return struct {
			Intent     string
			Confidence float64
		}{}, errors.New("LLM intent response is missing field conf_score")
	}

	confidence := *payload.ConfScore
	if confidence < 0 {
		confidence = 0
	}
	if confidence > 1 {
		confidence = 1
	}

	return struct {
		Intent     string
		Confidence float64
	}{
		Intent:     strings.TrimSpace(*payload.Intent),
		Confidence: confidence,
	}, nil
}
