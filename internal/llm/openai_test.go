package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOpenAIConverseToolRoundTrip(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %s", r.URL.Path)
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		if len(bodies) == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,
				"tool_calls":[{"id":"call_xyz","type":"function","function":{"name":"fetch_table_by_name","arguments":"{\"table\":\"orders\"}"}}]}}],
				"usage":{"prompt_tokens":300,"completion_tokens":40,"prompt_tokens_details":{"cached_tokens":200}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"SELECT count(*) FROM orders"}}],
			"usage":{"prompt_tokens":350,"completion_tokens":10}}`))
	}))
	defer srv.Close()

	meter := NewMeter()
	c := &OpenAICompatClient{BaseURL: srv.URL + "/v1", Model: "local-model", SystemPrompt: "default", Meter: meter}
	ctx := context.Background()

	req := ConverseRequest{
		System:    "agent system",
		Messages:  []Message{UserText("how many orders?")},
		Tools:     AskTools(),
		MaxTokens: 512,
		Cache:     true,
	}
	first, err := c.Converse(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if first.StopReason != StopToolUse || first.Text() != "" {
		t.Fatalf("first = %+v", first)
	}
	uses := first.ToolUses()
	if len(uses) != 1 || uses[0].ID != "call_xyz" || uses[0].Name != "fetch_table_by_name" || uses[0].Input["table"] != "orders" {
		t.Fatalf("tool uses = %+v", uses)
	}
	if first.Usage != (Usage{InputTokens: 100, CacheReadTokens: 200, OutputTokens: 40}) {
		t.Errorf("usage = %+v", first.Usage)
	}

	req.Messages = append(req.Messages, first.Message(), Message{Role: RoleUser, Content: []ContentBlock{
		ToolResultBlock("call_xyz", "no such column: total", true),
	}})
	second, err := c.Converse(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if second.StopReason != StopEndTurn || second.Text() != "SELECT count(*) FROM orders" {
		t.Fatalf("second = %+v", second)
	}

	b1 := bodies[0]
	if b1["max_tokens"] != float64(512) {
		t.Errorf("max_tokens = %v", b1["max_tokens"])
	}
	if tools, _ := b1["tools"].([]any); len(tools) != 3 {
		t.Errorf("tools sent = %d", len(tools))
	}
	m1 := b1["messages"].([]any)
	if sys := m1[0].(map[string]any); sys["role"] != "system" || sys["content"] != "agent system" {
		t.Errorf("system message = %v", sys)
	}

	m2 := bodies[1]["messages"].([]any)
	if len(m2) != 4 {
		t.Fatalf("messages sent = %d, want 4 (system, user, assistant, tool)", len(m2))
	}
	asst := m2[2].(map[string]any)
	if asst["role"] != "assistant" || asst["content"] != nil {
		t.Errorf("assistant message = %v", asst)
	}
	tc := asst["tool_calls"].([]any)[0].(map[string]any)
	fn := tc["function"].(map[string]any)
	if tc["id"] != "call_xyz" || tc["type"] != "function" || fn["name"] != "fetch_table_by_name" {
		t.Errorf("tool call sent = %v", tc)
	}
	var args map[string]any
	if s, ok := fn["arguments"].(string); !ok || json.Unmarshal([]byte(s), &args) != nil || args["table"] != "orders" {
		t.Errorf("arguments must be a JSON string, got %#v", fn["arguments"])
	}
	tool := m2[3].(map[string]any)
	if tool["role"] != "tool" || tool["tool_call_id"] != "call_xyz" || tool["content"] != "Error: no such column: total" {
		t.Errorf("tool message = %v", tool)
	}

	if meter.Requests() != 2 {
		t.Errorf("requests = %d", meter.Requests())
	}
	if u := meter.Usage(); u.TotalInput() != 650 || u.OutputTokens != 50 {
		t.Errorf("meter usage = %+v", u)
	}
}

func TestOpenAIIntentPassesSystemPromptPerCall(t *testing.T) {
	var systems []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		systems = append(systems, body.Messages[0]["content"])
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"{\"intent\":\"x\",\"conf_score\":0.7}"}}]}`))
	}))
	defer srv.Close()

	c := &OpenAICompatClient{BaseURL: srv.URL, Model: "m", SystemPrompt: "ask system", Meter: NewMeter()}
	intent, conf, err := c.GenerateIntent("", "q")
	if err != nil || intent != "x" || conf != 0.7 {
		t.Fatalf("intent = %q %v %v", intent, conf, err)
	}
	if _, err := c.Generate("", "q"); err != nil {
		t.Fatal(err)
	}
	if systems[0] != IntentSystemPrompt || systems[1] != "ask system" {
		t.Fatalf("systems sent = %v", systems)
	}
}
