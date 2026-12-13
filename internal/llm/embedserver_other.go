//go:build !windows

package llm

import "os"

// killWithParent has no portable equivalent here; StopEmbeddingServers stops
// the server at a normal exit.
func killWithParent(*os.Process) error { return errNoJob }
