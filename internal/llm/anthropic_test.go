package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeAnthropic serves /v1/messages and the batch endpoints well enough to
// exercise AnthropicClient without network access or cost.
func fakeAnthropic(t *testing.T) (*httptest.Server, *[]map[string]any) {
	t.Helper()
	var bodies []map[string]any
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/messages":
			b, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(b, &body)
			bodies = append(bodies, body)
			_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-5-5",
				"content":[{"type":"thinking","thinking":"","signature":"s"},
				           {"type":"text","text":"Looking up the table."},
				           {"type":"tool_use","id":"tu_1","name":"fetch_table_by_name","input":{"table":"orders"}}],
				"stop_reason":"tool_use","usage":{"input_tokens":1000,"output_tokens":200}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/messages/batches":
			_, _ = w.Write([]byte(`{"id":"msgbatch_1","type":"message_batch","processing_status":"in_progress",
				"request_counts":{"processing":2,"succeeded":0,"errored":0,"canceled":0,"expired":0},
				"created_at":"2026-12-01T00:00:00Z","expires_at":"2026-12-02T00:00:00Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/messages/batches/msgbatch_1":
			_, _ = w.Write([]byte(`{"id":"msgbatch_1","type":"message_batch","processing_status":"ended",
				"request_counts":{"processing":0,"succeeded":1,"errored":1,"canceled":0,"expired":0},
				"results_url":"` + srv.URL + `/v1/messages/batches/msgbatch_1/results",
				"created_at":"2026-12-01T00:00:00Z","expires_at":"2026-12-02T00:00:00Z","ended_at":"2026-12-01T00:01:00Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/messages/batches/msgbatch_1/results":
			w.Header().Set("Content-Type", "application/x-jsonl")
			lines := []string{
				`{"custom_id":"q2","result":{"type":"errored","error":{"type":"error","error":{"type":"overloaded_error","message":"busy"}}}}`,
				`{"custom_id":"q1","result":{"type":"succeeded","message":{"id":"m","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[{"type":"text","text":"SELECT 1"}],"stop_reason":"end_turn","usage":{"input_tokens":20000,"output_tokens":0}}}}`,
			}
			_, _ = w.Write([]byte(strings.Join(lines, "\n") + "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	return srv, &bodies
}

func TestAnthropicGenerateParsesTextToolsAndUsage(t *testing.T) {
	srv, bodies := fakeAnthropic(t)
	defer srv.Close()
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)

	c := NewAnthropicClient("test-key", "claude-haiku-5-5", "sys", "low", nil, nil)
	resp, err := c.Generate("", "how many orders?", AskTools()...)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "Looking up the table." {
		t.Errorf("content = %q", resp.Content)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "fetch_table_by_name" || resp.ToolCalls[0].Arguments["table"] != "orders" {
		t.Fatalf("tool calls = %+v", resp.ToolCalls)
	}

	body := (*bodies)[0]
	if body["model"] != "claude-haiku-5-5" {
		t.Errorf("model sent = %v", body["model"])
	}
	if oc, _ := body["output_config"].(map[string]any); oc["effort"] != "low" {
		t.Errorf("effort not sent: %v", body["output_config"])
	}
	if tools, _ := body["tools"].([]any); len(tools) != 3 {
		t.Errorf("tools sent = %d, want 3", len(tools))
	}
}

func TestAnthropicBatchMatchesByCustomIDAndPricesAtHalf(t *testing.T) {
	srv, _ := fakeAnthropic(t)
	defer srv.Close()
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)

	c := NewAnthropicClient("test-key", "claude-haiku-5-5", "sys", "", nil, nil)
	id, err := c.SubmitBatch("", []BatchItem{{ID: "q1", Prompt: "a"}, {ID: "q2", Prompt: "b"}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.WaitBatch(id, time.Millisecond, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if r := res["q1"]; r.Err != nil || r.Response.Content != "SELECT 1" {
		t.Fatalf("q1 = %+v", r)
	}
	// 20K input tokens at $0.10/M, halved for batch = $0.001
	if got := res["q1"].CostUSD; got < 0.000999 || got > 0.001001 {
		t.Errorf("q1 batch cost = %v, want 0.001", got)
	}
	if r := res["q2"]; r.Err == nil || !strings.Contains(r.Err.Error(), "LLM API request failed") {
		t.Fatalf("q2 should be a provider error, got %+v", r)
	}
}

// fakeAnthropicConversation answers the first /v1/messages call with a
// tool_use and the second with final text, recording request bodies.
func fakeAnthropicConversation(t *testing.T) (*httptest.Server, *[]map[string]any) {
	t.Helper()
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		bodies = append(bodies, body)
		if len(bodies) == 1 {
			_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-5-5",
				"content":[{"type":"thinking","thinking":"","signature":"s"},
				           {"type":"text","text":"Checking columns."},
				           {"type":"tool_use","id":"toolu_abc","name":"fetch_table_by_name","input":{"table":"orders"}}],
				"stop_reason":"tool_use",
				"usage":{"input_tokens":100,"output_tokens":50,"cache_creation_input_tokens":2000,"cache_read_input_tokens":0}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"msg_2","type":"message","role":"assistant","model":"claude-haiku-5-5",
			"content":[{"type":"text","text":"SELECT count(*) FROM orders"}],
			"stop_reason":"end_turn",
			"usage":{"input_tokens":120,"output_tokens":20,"cache_creation_input_tokens":0,"cache_read_input_tokens":2000}}`))
	}))
	return srv, &bodies
}

func TestAnthropicConverseToolRoundTrip(t *testing.T) {
	srv, bodies := fakeAnthropicConversation(t)
	defer srv.Close()
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)

	meter := NewMeter()
	c := NewAnthropicClient("test-key", "claude-haiku-5-5", "default system", "", nil, nil)
	c.Meter = meter
	ctx := context.Background()

	req := ConverseRequest{
		System:   "agent system",
		Messages: []Message{UserText("how many orders?")},
		Tools:    AskTools(),
		Cache:    true,
	}
	first, err := c.Converse(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if first.StopReason != StopToolUse {
		t.Errorf("stop reason = %q", first.StopReason)
	}
	if len(first.Content) != 3 || first.Content[0].Type != BlockThinking || first.Text() != "Checking columns." {
		t.Fatalf("content (thinking kept first, out of Text) = %+v", first.Content)
	}
	uses := first.ToolUses()
	if len(uses) != 1 || uses[0].ID != "toolu_abc" || uses[0].Name != "fetch_table_by_name" || uses[0].Input["table"] != "orders" {
		t.Fatalf("tool uses = %+v", uses)
	}
	if first.Usage != (Usage{InputTokens: 100, OutputTokens: 50, CacheWriteTokens: 2000}) {
		t.Errorf("usage = %+v", first.Usage)
	}

	req.Messages = append(req.Messages, first.Message(), Message{Role: RoleUser, Content: []ContentBlock{
		ToolResultBlock("toolu_abc", "orders(id, total)", false),
	}})
	req.Cache = false
	second, err := c.Converse(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if second.StopReason != StopEndTurn || second.Text() != "SELECT count(*) FROM orders" || len(second.ToolUses()) != 0 {
		t.Fatalf("second = %+v", second)
	}

	// Request 1: system, tools, top-level cache_control.
	b1 := (*bodies)[0]
	if sys, _ := b1["system"].([]any); len(sys) != 1 || sys[0].(map[string]any)["text"] != "agent system" {
		t.Errorf("system sent = %v", b1["system"])
	}
	if cc, _ := b1["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
		t.Errorf("cache_control missing when Cache is true: %v", b1["cache_control"])
	}
	// Request 2: no cache_control; history with ids preserved.
	b2 := (*bodies)[1]
	if _, ok := b2["cache_control"]; ok {
		t.Errorf("cache_control sent when Cache is false")
	}
	msgs, _ := b2["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages sent = %d, want 3", len(msgs))
	}
	asst := msgs[1].(map[string]any)
	if asst["role"] != "assistant" {
		t.Fatalf("message 1 role = %v", asst["role"])
	}
	ablocks := asst["content"].([]any)
	tu := ablocks[len(ablocks)-1].(map[string]any)
	if tu["type"] != "tool_use" || tu["id"] != "toolu_abc" || tu["name"] != "fetch_table_by_name" || tu["input"].(map[string]any)["table"] != "orders" {
		t.Errorf("assistant tool_use sent = %v", tu)
	}
	user := msgs[2].(map[string]any)
	tr := user["content"].([]any)[0].(map[string]any)
	if user["role"] != "user" || tr["type"] != "tool_result" || tr["tool_use_id"] != "toolu_abc" || tr["is_error"] != false {
		t.Errorf("tool_result sent = %v", user)
	}

	// Meter: two requests; cost uses cache multipliers.
	if meter.Requests() != 2 {
		t.Errorf("requests = %d", meter.Requests())
	}
	want := EstimateUsageCost("claude-haiku-5-5", first.Usage, false) + EstimateUsageCost("claude-haiku-5-5", second.Usage, false)
	if got := meter.CostUSD(); got != want || got == 0 {
		t.Errorf("meter cost = %v, want %v", got, want)
	}
}

func TestAnthropicIntentPassesSystemPromptPerCall(t *testing.T) {
	var systems []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			System []struct{ Text string } `json:"system"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		s := ""
		if len(body.System) > 0 {
			s = body.System[0].Text
		}
		systems = append(systems, s)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"m","type":"message","role":"assistant","model":"x",
			"content":[{"type":"text","text":"{\"intent\":\"count orders\",\"conf_score\":0.9}"}],
			"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer srv.Close()
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)

	c := NewAnthropicClient("k", "claude-haiku-5-5", "ask system", "", nil, nil)
	c.Meter = NewMeter()
	if _, _, err := c.GenerateIntent("", "q"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Generate("", "q"); err != nil {
		t.Fatal(err)
	}
	if systems[0] != IntentSystemPrompt || systems[1] != "ask system" || c.SystemPrompt != "ask system" {
		t.Fatalf("systems sent = %q, client prompt now %q", systems, c.SystemPrompt)
	}
}

func TestAnthropicRefusalIsAnError(t *testing.T) {
	msg := `{"id":"m","type":"message","role":"assistant","model":"x","content":[],"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber"},"usage":{"input_tokens":1,"output_tokens":1}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(msg))
	}))
	defer srv.Close()
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)

	c := NewAnthropicClient("k", "claude-haiku-5-5", "", "", nil, nil)
	if _, err := c.Generate("", "q"); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("expected refusal error, got %v", err)
	}
}
