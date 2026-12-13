package llm

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMain lets the test binary play a fake llama-server: when
// SQLLM_FAKE_EMBED_SERVER is set it serves /health and /v1/embeddings on the
// --host/--port it was given, notes each start in that file, and never returns.
func TestMain(m *testing.M) {
	if starts := os.Getenv("SQLLM_FAKE_EMBED_SERVER"); starts != "" {
		fakeEmbedServer(starts)
		return
	}
	os.Exit(m.Run())
}

func fakeEmbedServer(startsFile string) {
	var host, port string
	for i := 1; i < len(os.Args)-1; i++ {
		switch os.Args[i] {
		case "--host":
			host = os.Args[i+1]
		case "--port":
			port = os.Args[i+1]
		}
	}
	f, _ := os.OpenFile(startsFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	fmt.Fprintln(f, strings.Join(os.Args[1:], " "))
	f.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{"status":"ok"}`)) })
	mux.HandleFunc("/v1/embeddings", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":[{"embedding":[0.6,0.8]}]}`))
	})
	_ = http.ListenAndServe(net.JoinHostPort(host, port), mux)
	os.Exit(0)
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return port
}

func newManaged(baseURL string, spec EmbeddingServer) Embedder {
	e, err := NewEmbedder(Config{EmbeddingProvider: ProviderOpenAI, EmbeddingBaseURL: baseURL, EmbeddingServer: &spec})
	if err != nil {
		panic(err)
	}
	return e
}

// The server is started once for two embedders on the same address, gets
// the model and embedding flags, serves embeddings, and is gone after
// StopEmbeddingServers.
func TestEmbeddingServerStartsOnceAndStops(t *testing.T) {
	dir := t.TempDir()
	starts := filepath.Join(dir, "starts.txt")
	t.Setenv("SQLLM_FAKE_EMBED_SERVER", starts)
	model := filepath.Join(dir, "model.gguf")
	if err := os.WriteFile(model, []byte("GGUF"), 0644); err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	base := "http://127.0.0.1:" + freePort(t) + "/v1"
	spec := EmbeddingServer{Command: exe, Model: model, LogPath: filepath.Join(dir, "server.log"), StartTimeout: 30 * time.Second}
	defer StopEmbeddingServers()

	for i, e := range []Embedder{newManaged(base, spec), newManaged(base, spec)} {
		v, err := e.Embed("qwen3-embedding", "hello")
		if err != nil || len(v) != 2 {
			t.Fatalf("embed %d: %v %v", i, v, err)
		}
	}
	data, _ := os.ReadFile(starts)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 {
		t.Fatalf("server started %d times", len(lines))
	}
	for _, want := range []string{"-m " + model, "--embedding", "--pooling last"} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("args %q lack %q", lines[0], want)
		}
	}

	StopEmbeddingServers()
	health, _, _ := healthURL(base)
	deadline := time.Now().Add(10 * time.Second)
	for healthy(&http.Client{Timeout: time.Second}, health) {
		if time.Now().After(deadline) {
			t.Fatal("server still answering after StopEmbeddingServers")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// A server that already answers is used as it is: nothing is started, even
// with a command that does not exist.
func TestEmbeddingServerAlreadyRunning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.Write([]byte("ok"))
			return
		}
		w.Write([]byte(`{"data":[{"embedding":[1,0,0]}]}`))
	}))
	defer srv.Close()
	defer StopEmbeddingServers()
	e := newManaged(srv.URL+"/v1", EmbeddingServer{Command: `C:\does\not\exist.exe`, Model: `C:\nope.gguf`})
	if v, err := e.Embed("m", "x"); err != nil || len(v) != 3 {
		t.Fatalf("embed: %v %v", v, err)
	}
}

// Nothing running and no command: a clear error.
func TestEmbeddingServerNotRunningNoCommand(t *testing.T) {
	defer StopEmbeddingServers()
	e := newManaged("http://127.0.0.1:"+freePort(t)+"/v1", EmbeddingServer{})
	if _, err := e.Embed("m", "x"); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("err %v", err)
	}
}
