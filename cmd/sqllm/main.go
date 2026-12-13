package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/SrabanMondal/text2sql/internal/cli"
	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/llm"
)

func main() {
	// Load .env from the working directory, then from next to the binary.
	// Already-set environment variables always win.
	loadEnv(".env")
	if exe, err := os.Executable(); err == nil {
		loadEnv(filepath.Join(filepath.Dir(exe), ".env"))
	}

	err := cli.NewRootCommand().Execute()
	// Stop any local embedding server sqllm started (on Windows it would
	// also die with this process; this keeps the exit tidy everywhere).
	llm.StopEmbeddingServers()
	if err != nil {
		os.Exit(1)
	}
}

func loadEnv(path string) {
	if err := config.LoadDotEnv(path); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not read %s: %v\n", path, err)
	}
}
