package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// fakeThinkingLoop answers three /v1/messages calls in turn:
// [thinking(empty, sig1), tool_use], [redacted_thinking, tool_use], [text].
func fakeThinkingLoop(t *testing.T) (*httptest.Server, *[]map[string]any) {
	t.Helper()
	replies := []string{
		`{"id":"m1","type":"message","role":"assistant","model":"claude-haiku-5-5",
		  "content":[{"type":"thinking","thinking":"","signature":"sig1"},
		             {"type":"tool_use","id":"tu_1","name":"fetch_table_by_name","input":{"table":"orders"}}],
		  "stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5}}`,
		`{"id":"m2","type":"message","role":"assistant","model":"claude-haiku-5-5",
		  "content":[{"type":"redacted_thinking","data":"ENCRYPTED=="},
		             {"type":"tool_use","id":"tu_2","name":"fetch_table_by_name","input":{"table":"customers"}}],
		  "stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5}}`,
		`{"id":"m3","type":"message","role":"assistant","model":"claude-haiku-5-5",
		  "content":[{"type":"text","text":"SELECT 1"}],
		  "stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}`,
	}
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(b, &body); err != nil {
			t.Errorf("request body is not JSON: %v", err)
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(replies[min(len(bodies), len(replies))-1]))
	}))
	return srv, &bodies
}

func blocksOf(t *testing.T, msg any) []map[string]any {
	t.Helper()
	m := msg.(map[string]any)
	var out []map[string]any
	for _, b := range m["content"].([]any) {
		out = append(out, b.(map[string]any))
	}
	return out
}

func TestAnthropicThinkingBlocksRoundTripUnchanged(t *testing.T) {
	srv, bodies := fakeThinkingLoop(t)
	defer srv.Close()
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)

	c := NewAnthropicClient("k", "claude-haiku-5-5", "sys", "", nil, nil)
	c.Meter = NewMeter()
	ctx := context.Background()
	req := ConverseRequest{Messages: []Message{UserText("q")}, Tools: AskTools()}

	for turn := 0; turn < 3; turn++ {
		resp, err := c.Converse(ctx, req)
		if err != nil {
			t.Fatalf("turn %d: %v", turn, err)
		}
		switch turn {
		case 0, 1:
			if len(resp.Content) != 2 || resp.Content[0].Type != BlockThinking || len(resp.Content[0].Raw) == 0 {
				t.Fatalf("turn %d content = %+v", turn, resp.Content)
			}
			if resp.Text() != "" {
				t.Errorf("turn %d: Text() includes thinking: %q", turn, resp.Text())
			}
			uses := resp.ToolUses()
			if len(uses) != 1 || uses[0].Type != BlockToolUse {
				t.Fatalf("turn %d: ToolUses() = %+v", turn, uses)
			}
			req.Messages = append(req.Messages, resp.Message(), Message{Role: RoleUser, Content: []ContentBlock{
				ToolResultBlock(uses[0].ID, "rows", false),
			}})
		case 2:
			if resp.Text() != "SELECT 1" || len(resp.ToolUses()) != 0 {
				t.Fatalf("final = %+v", resp)
			}
		}
	}

	wantThinking := map[string]any{"type": "thinking", "thinking": "", "signature": "sig1"}
	wantRedacted := map[string]any{"type": "redacted_thinking", "data": "ENCRYPTED=="}

	// Request 2 replays turn 1's thinking before its tool_use.
	m2 := (*bodies)[1]["messages"].([]any)
	if len(m2) != 3 {
		t.Fatalf("request 2 messages = %d", len(m2))
	}
	a1 := blocksOf(t, m2[1])
	if len(a1) != 2 || !reflect.DeepEqual(a1[0], wantThinking) || a1[1]["type"] != "tool_use" || a1[1]["id"] != "tu_1" {
		t.Fatalf("request 2 assistant blocks = %v", a1)
	}

	// Request 3 replays both, each in place, unchanged.
	m3 := (*bodies)[2]["messages"].([]any)
	if len(m3) != 5 {
		t.Fatalf("request 3 messages = %d", len(m3))
	}
	if a := blocksOf(t, m3[1]); len(a) != 2 || !reflect.DeepEqual(a[0], wantThinking) || a[1]["id"] != "tu_1" {
		t.Fatalf("request 3 first assistant blocks = %v", a)
	}
	if a := blocksOf(t, m3[3]); len(a) != 2 || !reflect.DeepEqual(a[0], wantRedacted) || a[1]["id"] != "tu_2" {
		t.Fatalf("request 3 second assistant blocks = %v", a)
	}
}

func TestAnthropicTextAfterToolResultInOneUserMessage(t *testing.T) {
	msgs, err := toAnthropicMessages([]Message{
		UserText("q"),
		{Role: RoleAssistant, Content: []ContentBlock{ToolUseBlock("tu_1", "run_sql", map[string]any{"sql": "SELECT 1"})}},
		{Role: RoleUser, Content: []ContentBlock{
			ToolResultBlock("tu_1", "1 row", false),
			TextBlock("Budget nearly used: submit your answer now."),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(msgs[2])
	if err != nil {
		t.Fatal(err)
	}
	var user map[string]any
	_ = json.Unmarshal(raw, &user)
	blocks := blocksOf(t, user)
	if user["role"] != "user" || len(blocks) != 2 {
		t.Fatalf("user message = %s", raw)
	}
	if blocks[0]["type"] != "tool_result" || blocks[0]["tool_use_id"] != "tu_1" {
		t.Errorf("first block = %v", blocks[0])
	}
	if blocks[1]["type"] != "text" || blocks[1]["text"] != "Budget nearly used: submit your answer now." {
		t.Errorf("second block = %v", blocks[1])
	}
}

func TestOpenAISkipsThinkingBlocks(t *testing.T) {
	msgs, err := toOpenAIMessages("", []Message{
		UserText("q"),
		{Role: RoleAssistant, Content: []ContentBlock{
			{Type: BlockThinking, Raw: json.RawMessage(`{"type":"thinking","thinking":"","signature":"sig1"}`)},
			TextBlock("Looking."),
			ToolUseBlock("tu_1", "run_sql", map[string]any{"sql": "SELECT 1"}),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(msgs)
	if strings.Contains(string(raw), "sig1") || strings.Contains(string(raw), "thinking") {
		t.Fatalf("thinking leaked into OpenAI request: %s", raw)
	}
	if len(msgs) != 2 || msgs[1].Content == nil || *msgs[1].Content != "Looking." || len(msgs[1].ToolCalls) != 1 {
		t.Fatalf("assistant message = %s", raw)
	}
}

func TestConverseWithRetryRetriesOverloadedThenSucceeds(t *testing.T) {
	old := retryDelay
	retryDelay = func(int) time.Duration { return time.Millisecond }
	defer func() { retryDelay = old }()

	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		// Stop the SDK's own retries so sqllm's policy is what is tested.
		w.Header().Set("x-should-retry", "false")
		switch calls {
		case 1:
			w.WriteHeader(529)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"api_error","message":"unavailable"}}`))
		default:
			_, _ = w.Write([]byte(`{"id":"m","type":"message","role":"assistant","model":"claude-haiku-5-5",
				"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
		}
	}))
	defer srv.Close()
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)

	c := NewAnthropicClient("k", "claude-haiku-5-5", "", "", nil, nil)
	c.Meter = NewMeter()
	resp, err := ConverseWithRetry(context.Background(), c, ConverseRequest{Messages: []Message{UserText("q")}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text() != "ok" || calls != 3 {
		t.Fatalf("text = %q after %d calls, want ok after 3", resp.Text(), calls)
	}
}

func TestConverseWithRetryStopsOnPermanentError(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`))
	}))
	defer srv.Close()
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)

	c := NewAnthropicClient("k", "claude-haiku-5-5", "", "", nil, nil)
	c.Meter = NewMeter()
	if _, err := ConverseWithRetry(context.Background(), c, ConverseRequest{Messages: []Message{UserText("q")}}, nil); err == nil || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("err = %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (400 is not retried)", calls)
	}
}
