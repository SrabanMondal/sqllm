package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// captureServer answers every /chat/completions request with the next reply
// in order (the last one repeats) and keeps each raw request body.
func captureServer(t *testing.T, replies ...string) (*httptest.Server, *[][]byte) {
	t.Helper()
	var bodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, b)
		i := len(bodies) - 1
		if i >= len(replies) {
			i = len(replies) - 1
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(replies[i]))
	}))
	t.Cleanup(srv.Close)
	return srv, &bodies
}

// geminiToolReply is shaped like Gemini's OpenAI-compatible reply to a
// parallel tool call: the thought signature sits only on the first call.
const geminiToolReply = `{"choices":[{"finish_reason":"tool_calls","index":0,"message":{"role":"assistant","content":null,
	"extra_content":{"google":{"thought_signature":"TXNnU2ln"}},
	"tool_calls":[
	  {"extra_content":{"google":{"thought_signature":"Q2lr+/ab=="}},"function":{"arguments":"{\"table\":\"orders\"}","name":"fetch_table_by_name"},"id":"function-call-1","type":"function"},
	  {"function":{"arguments":"{\"table\":\"users\"}","name":"fetch_table_by_name"},"id":"function-call-2","type":"function"}]}}],
	"model":"gemini-x","object":"chat.completion","usage":{"completion_tokens":20,"prompt_tokens":100,"total_tokens":120}}`

func TestOpenAIToolCallExtrasSurviveNextTurn(t *testing.T) {
	srv, bodies := captureServer(t, geminiToolReply,
		`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"SELECT 1"}}]}`)
	c := &OpenAICompatClient{BaseURL: srv.URL, Model: "gemini-x", Meter: NewMeter()}
	req := ConverseRequest{Messages: []Message{UserText("q")}, Tools: AskTools()}

	first, err := c.Converse(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	uses := first.ToolUses()
	if len(uses) != 2 || string(uses[0].Raw) != `{"extra_content":{"google":{"thought_signature":"Q2lr+/ab=="}}}` || uses[1].Raw != nil {
		t.Fatalf("tool uses = %+v", uses)
	}
	if first.Text() != "" || first.StopReason != StopToolUse {
		t.Fatalf("first = %+v", first)
	}

	req.Messages = append(req.Messages, first.Message(), Message{Role: RoleUser, Content: []ContentBlock{
		ToolResultBlock("function-call-1", "orders(id)", false),
		ToolResultBlock("function-call-2", "users(id)", false),
	}})
	if _, err := c.Converse(context.Background(), req); err != nil {
		t.Fatal(err)
	}

	var sent struct {
		Messages []map[string]json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal((*bodies)[1], &sent); err != nil {
		t.Fatal(err)
	}
	if len(sent.Messages) != 4 {
		t.Fatalf("messages = %d", len(sent.Messages))
	}
	asst := sent.Messages[1]
	if string(asst["extra_content"]) != `{"google":{"thought_signature":"TXNnU2ln"}}` || string(asst["content"]) != "null" {
		t.Errorf("assistant message = %s", (*bodies)[1])
	}
	var calls []map[string]json.RawMessage
	if err := json.Unmarshal(asst["tool_calls"], &calls); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || string(calls[0]["extra_content"]) != `{"google":{"thought_signature":"Q2lr+/ab=="}}` {
		t.Fatalf("tool calls sent = %s", asst["tool_calls"])
	}
	if _, ok := calls[1]["extra_content"]; ok {
		t.Errorf("second call gained extra_content: %s", asst["tool_calls"])
	}
	if string(calls[0]["id"]) != `"function-call-1"` {
		t.Errorf("id = %s", calls[0]["id"])
	}

	// Replaying the same history to Anthropic drops the carrier text block
	// and keeps the tool calls.
	am, err := toAnthropicMessages(req.Messages)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(am[1])
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Content []map[string]any `json:"content"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Content) != 2 || parsed.Content[0]["type"] != "tool_use" {
		t.Errorf("anthropic assistant message = %s, want 2 tool_use blocks", raw)
	}
}

func TestOpenAIEmbedGeminiShape(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/openai/embeddings" || r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("path = %s auth = %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","embedding":[0.25,-0.5,1e-3],"index":0}],
			"model":"gemini-embedding-001","usage":{"prompt_tokens":3,"total_tokens":3}}`))
	}))
	defer srv.Close()

	c := &OpenAICompatClient{BaseURL: srv.URL + "/v1beta/openai/", APIKey: "k", Meter: NewMeter()}
	emb, err := c.Embed("gemini-embedding-001", "orders table")
	if err != nil {
		t.Fatal(err)
	}
	if len(emb) != 3 || emb[0] != 0.25 || emb[1] != -0.5 {
		t.Fatalf("embedding = %v", emb)
	}
	if len(got) != 2 || got["model"] != "gemini-embedding-001" || got["input"] != "orders table" {
		t.Fatalf("request = %v", got)
	}
}

// TestOpenAIRequestGoldenNoExtras pins the exact bytes of a multi-turn request
// to a server that returns no extra fields. The golden file was written by
// the client before tool-call extras were kept (set SQLLM_UPDATE_GOLDEN=1 to
// rewrite it on purpose).
func TestOpenAIRequestGoldenNoExtras(t *testing.T) {
	srv, bodies := captureServer(t,
		`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"Looking.","refusal":null,
			"tool_calls":[{"id":"call_1","type":"function","index":0,"function":{"name":"fetch_table_by_name","arguments":"{\"table\":\"orders\"}"}},
			{"id":"call_2","type":"function","function":{"name":"fetch_table_by_name","arguments":"{\"table\":\"users\"}"}}]}}],
			"usage":{"prompt_tokens":10,"completion_tokens":5}}`,
		`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"SELECT 1"}}]}`)

	c := &OpenAICompatClient{BaseURL: srv.URL, Model: "local-model", Meter: NewMeter()}
	req := ConverseRequest{
		System:    "agent system",
		Messages:  []Message{UserText("how many orders?")},
		Tools:     AskTools(),
		MaxTokens: 256,
	}
	first, err := c.Converse(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	req.Messages = append(req.Messages, first.Message(), Message{Role: RoleUser, Content: []ContentBlock{
		ToolResultBlock("call_1", "orders(id, total)", false),
		ToolResultBlock("call_2", "no such table", true),
		TextBlock("continue"),
	}})
	if _, err := c.Converse(context.Background(), req); err != nil {
		t.Fatal(err)
	}

	got := (*bodies)[1]
	path := filepath.Join("testdata", "openai_request_no_extras.golden.json")
	if os.Getenv("SQLLM_UPDATE_GOLDEN") == "1" {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("request bytes changed\n got: %s\nwant: %s", got, want)
	}
}
