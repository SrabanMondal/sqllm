package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/SrabanMondal/text2sql/internal/cli"
	"github.com/SrabanMondal/text2sql/internal/config"
)

func main() {
	// Load .env from the working directory, then from next to the binary.
	// Already-set environment variables always win.
	loadEnv(".env")
	if exe, err := os.Executable(); err == nil {
		loadEnv(filepath.Join(filepath.Dir(exe), ".env"))
	}

	if err := cli.NewRootCommand().Execute(); err != nil {
		os.Exit(1)
	}
}

func loadEnv(path string) {
	if err := config.LoadDotEnv(path); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not read %s: %v\n", path, err)
	}
}
