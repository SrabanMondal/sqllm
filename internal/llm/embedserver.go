package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// EmbeddingServer is a local embedding server sqllm starts on demand,
// llama.cpp's llama-server: the first embedding request checks the server's
// /health; when nothing answers, sqllm starts Command with the model, waits
// until /health is ok, and stops it when sqllm exits. A server that already
// answers on that address is used as it is and left running.
type EmbeddingServer struct {
	Command string   // path to llama-server(.exe)
	Model   string   // path to the GGUF model file
	Args    []string // extra arguments; empty means "--pooling last -c 8192"
	// StartTimeout is how long to wait for /health after starting (0 = 120 s).
	StartTimeout time.Duration
	// LogPath receives the server's output ("" = ~/.sqllm/logs/embedding-server.log).
	LogPath string
}

// managedEmbedder makes sure its server runs before each embedding call.
type managedEmbedder struct {
	inner   Embedder
	baseURL string
	spec    EmbeddingServer
	log     *slog.Logger
}

func (m *managedEmbedder) Embed(model, input string) ([]float32, error) {
	if err := ensureEmbeddingServer(m.baseURL, m.spec, m.log); err != nil {
		return nil, err
	}
	return m.inner.Embed(model, input)
}

// serverState is one base URL's server: ready once /health answered.
type serverState struct {
	mu    sync.Mutex
	ready bool
	cmd   *exec.Cmd // nil when the server was already running
	logF  *os.File
}

var (
	serversMu sync.Mutex
	servers   = map[string]*serverState{}
)

// healthURL is the /health address of an OpenAI-style base URL
// (http://127.0.0.1:8081/v1 → http://127.0.0.1:8081/health).
func healthURL(baseURL string) (string, *url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" {
		return "", nil, fmt.Errorf("embedding server: bad base_url %q", baseURL)
	}
	h := *u
	h.Path, h.RawQuery = "/health", ""
	return h.String(), u, nil
}

func healthy(client *http.Client, health string) bool {
	resp, err := client.Get(health)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// ensureEmbeddingServer starts the server behind baseURL once per process,
// unless one already answers.
func ensureEmbeddingServer(baseURL string, spec EmbeddingServer, log *slog.Logger) error {
	if log == nil {
		log = slog.Default()
	}
	key := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	serversMu.Lock()
	st, ok := servers[key]
	if !ok {
		st = &serverState{}
		servers[key] = st
	}
	serversMu.Unlock()

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.ready {
		return nil
	}
	health, u, err := healthURL(baseURL)
	if err != nil {
		return err
	}
	probe := &http.Client{Timeout: 2 * time.Second}
	if healthy(probe, health) {
		st.ready = true
		log.Info("embedding server already running", "url", key)
		return nil
	}
	if strings.TrimSpace(spec.Command) == "" || strings.TrimSpace(spec.Model) == "" {
		return fmt.Errorf("embedding server at %s is not running, and the profile names no embedding.server command and model to start it", key)
	}
	for _, p := range []string{spec.Command, spec.Model} {
		if _, err := os.Stat(p); err != nil {
			return fmt.Errorf("embedding server: %w", err)
		}
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		return fmt.Errorf("embedding server: base_url %q needs a host and port, e.g. http://127.0.0.1:8081/v1", baseURL)
	}
	args := []string{"-m", spec.Model, "--host", host, "--port", port, "--embedding"}
	if len(spec.Args) == 0 {
		args = append(args, "--pooling", "last", "-c", "8192")
	} else {
		args = append(args, spec.Args...)
	}
	logPath := spec.LogPath
	if logPath == "" {
		home, _ := os.UserHomeDir()
		logPath = filepath.Join(home, ".sqllm", "logs", "embedding-server.log")
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0755); err != nil {
		return err
	}
	logF, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	cmd := exec.Command(spec.Command, args...)
	cmd.Stdout, cmd.Stderr = logF, logF
	if err := cmd.Start(); err != nil {
		logF.Close()
		return fmt.Errorf("start embedding server: %w", err)
	}
	if err := killWithParent(cmd.Process); err != nil {
		log.Warn("embedding server: could not tie it to sqllm's lifetime; it is stopped at exit instead", "error", err)
	}
	st.cmd, st.logF = cmd, logF
	log.Info("starting embedding server", "command", spec.Command, "model", spec.Model, "url", key, "log", logPath)

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	timeout := spec.StartTimeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-exited:
			st.cmd = nil
			logF.Close()
			return fmt.Errorf("embedding server exited before it was ready (%v); see %s", err, logPath)
		case <-ctx.Done():
			stopServer(st)
			return fmt.Errorf("embedding server not ready after %s; see %s", timeout, logPath)
		case <-tick.C:
			if healthy(probe, health) {
				st.ready = true
				log.Info("embedding server ready", "url", key)
				return nil
			}
		}
	}
}

func stopServer(st *serverState) {
	if st.cmd != nil && st.cmd.Process != nil {
		_ = st.cmd.Process.Kill()
	}
	if st.logF != nil {
		st.logF.Close()
	}
	st.cmd, st.logF, st.ready = nil, nil, false
}

// StopEmbeddingServers stops every embedding server this process started
// (servers it found already running are left alone). Call it before exit; on
// Windows the servers also die with the process on their own.
func StopEmbeddingServers() {
	serversMu.Lock()
	defer serversMu.Unlock()
	for k, st := range servers {
		st.mu.Lock()
		stopServer(st)
		st.mu.Unlock()
		delete(servers, k)
	}
}

// errNoJob is returned by killWithParent where it has no effect.
var errNoJob = errors.New("not supported on this system")
