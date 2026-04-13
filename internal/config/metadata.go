package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// MetadataDBPath returns the isolated metadata DB file path for a target db URL.
// Path format: ~/.sqllm/metadata/<sha256-prefix>.db
func MetadataDBPath(dbURL string) (string, error) {
	normalized := strings.TrimSpace(dbURL)
	if normalized == "" {
		return "", errors.New("db-url is empty")
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to resolve user home dir: %w", err)
	}

	metadataDir := filepath.Join(home, ".sqllm", "metadata")
	if err := os.MkdirAll(metadataDir, 0755); err != nil {
		return "", fmt.Errorf("failed to create metadata directory: %w", err)
	}

	hash := sha256.Sum256([]byte(normalized))
	id := hex.EncodeToString(hash[:8])

	return filepath.Join(metadataDir, id+".db"), nil
}
