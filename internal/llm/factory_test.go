package llm

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Chat goes to one OpenAI-compatible server; Embed goes to another
// (for example Ollama's /v1 endpoint) with no API key.
func TestComposedClientRoutesChatAndEmbeddings(t *testing.T) {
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
	embedAuth := "unset"
	var embedBody map[string]any
	embed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			t.Errorf("embedding server got path %s", r.URL.Path)
		}
		embedHits++
		embedAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&embedBody)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []any{map[string]any{"embedding": []float32{0.1, 0.2}}},
		})
	}))
	defer embed.Close()

	meter := NewMeter()
	c, err := NewClient(Config{
		Provider:          ProviderOpenAI,
		BaseURL:           chat.URL + "/v1/",
		APIKey:            "k",
		Model:             "m",
		EmbeddingProvider: ProviderOpenAI,
		EmbeddingBaseURL:  embed.URL + "/v1",
		Meter:             meter,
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

	v, err := c.Embed("qwen3-embedding:0.6b", "text")
	if err != nil {
		t.Fatal(err)
	}
	if len(v) != 2 || embedHits != 1 {
		t.Errorf("embedding = %v, hits = %d", v, embedHits)
	}
	if embedAuth != "" {
		t.Errorf("embedding request without key sent Authorization %q", embedAuth)
	}
	if embedBody["model"] != "qwen3-embedding:0.6b" || embedBody["input"] != "text" {
		t.Errorf("embedding body = %v", embedBody)
	}
	if meter.Requests() != 1 {
		t.Errorf("meter counted %d chat requests, want 1 (embeddings are not counted)", meter.Requests())
	}
}

func TestOpenAIProviderRequiresBaseURL(t *testing.T) {
	if _, err := NewClient(Config{Provider: ProviderOpenAI, APIKey: "k", Model: "m"}); err == nil {
		t.Fatal("expected error for missing base URL")
	}
}

func TestRemovedProvidersFailWithRewriteHint(t *testing.T) {
	for _, p := range []string{"ollama", "openrouter"} {
		_, err := NewClient(Config{Provider: Provider(p), BaseURL: "http://x", Model: "m"})
		if err == nil || !strings.Contains(err.Error(), `provider "openai"`) {
			t.Errorf("%s: want rewrite hint, got %v", p, err)
		}
		_, err = NewClient(Config{Provider: ProviderOpenAI, BaseURL: "http://x", Model: "m", EmbeddingProvider: Provider(p), EmbeddingBaseURL: "http://y"})
		if err == nil || !strings.Contains(err.Error(), "embedding") {
			t.Errorf("%s embedding: want error, got %v", p, err)
		}
	}
}

func TestAnthropicWithoutEmbeddingEndpointErrorsOnEmbed(t *testing.T) {
	c, err := NewClient(Config{Provider: ProviderAnthropic, APIKey: "k", Model: "claude-haiku-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Embed("e", "x"); err == nil || !strings.Contains(err.Error(), "embedding") {
		t.Fatalf("expected embedding config error, got %v", err)
	}
	if _, ok := AsBatchGenerator(c); !ok {
		t.Fatal("anthropic client should expose batches through the composed client")
	}

	oc, err := NewClient(Config{Provider: ProviderOpenAI, BaseURL: "http://x", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := AsBatchGenerator(oc); ok {
		t.Fatal("openai client should not offer batches")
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
