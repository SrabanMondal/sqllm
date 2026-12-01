package llm

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Chat goes to the OpenAI-compatible server; Embed goes to the Ollama server.
func TestSplitClientRoutesChatAndEmbeddings(t *testing.T) {
	var chatAuth string
	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("chat server got path %s", r.URL.Path)
		}
		chatAuth = r.Header.Get("Authorization")
		w.Header().Set("x-routed-via", "test/model")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "SELECT 1"}}},
		})
	}))
	defer chat.Close()

	embedHits := 0
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		embedHits++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"embedding":  []float32{0.1, 0.2},
			"embeddings": [][]float32{{0.1, 0.2}},
		})
	}))
	defer ollama.Close()

	c, err := NewClient(Config{
		Provider:          ProviderOpenAI,
		BaseURL:           chat.URL + "/v1/",
		APIKey:            "k",
		Model:             "m",
		EmbeddingProvider: ProviderOllama,
		EmbeddingBaseURL:  ollama.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	resp, err := c.Generate("", "q")
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "SELECT 1" {
		t.Errorf("content = %q", resp.Content)
	}
	if chatAuth != "Bearer k" {
		t.Errorf("auth header = %q", chatAuth)
	}

	if _, err := c.Embed("e", "text"); err != nil {
		t.Fatal(err)
	}
	if embedHits != 1 {
		t.Errorf("embedding server hits = %d, want 1", embedHits)
	}
}

func TestOpenAIProviderRequiresBaseURL(t *testing.T) {
	if _, err := NewClient(Config{Provider: ProviderOpenAI, APIKey: "k", Model: "m"}); err == nil {
		t.Fatal("expected error for missing base URL")
	}
}

func TestNoCandidateModelIsNotRetried(t *testing.T) {
	err := httpError(503, []byte(`{"error":"No candidate model has a configured, usable provider key"}`))
	if isTransientLLMError(err) {
		t.Fatal("503 no-candidate-model should not be retried")
	}
	if !isTransientLLMError(httpError(502, []byte("upstream provider errors"))) {
		t.Fatal("502 should be retried")
	}
}
