package cli

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/llm"
	runtimecfg "github.com/SrabanMondal/text2sql/internal/runtime"
	"github.com/SrabanMondal/text2sql/internal/server"
)

// chainLinkAsker is the serve adapter with real OpenAI-compatible clients
// pointed at url, as profile name.
func chainLinkAsker(t *testing.T, name, url string) *pipelineAsker {
	t.Helper()
	a := fakeAsker(t, nil)
	a.name = name
	a.timeout = time.Minute
	a.clients = func(rt *runtimecfg.Runtime) (askClients, error) {
		c, err := llm.NewClient(llm.Config{Provider: llm.ProviderOpenAI, BaseURL: url, Model: serveTestModel,
			HTTPClient: http.DefaultClient, Meter: rt.Meter, Pacer: &llm.Pacer{}, Log: quietLog()})
		return askClients{ask: c, plain: c, repair: c}, err
	}
	return a
}

// submitProvider answers every chat call with a submit_sql tool call.
func submitProvider(calls *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,
			"tool_calls":[{"id":"call_1","type":"function","function":{"name":"submit_sql","arguments":"{\"sql\":\"SELECT COUNT(*) AS n FROM orders\"}"}}]}}],
			"usage":{"prompt_tokens":300,"completion_tokens":40}}`))
	}
}

// End to end through the real client and withRetry: a provider that answers
// 429 to everything is retried, gives up busy, and the question starts again
// on the next provider, which answers.
func TestServeChainFailsOverThroughRealRetries(t *testing.T) {
	fastLLMRetries(t, time.Millisecond)
	var limited, answered atomic.Int32
	groq := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limited.Add(1)
		http.Error(w, `{"error":{"message":"Rate limit reached"}}`, http.StatusTooManyRequests)
	}))
	t.Cleanup(groq.Close)
	nim := httptest.NewServer(submitProvider(&answered))
	t.Cleanup(nim.Close)

	chain, err := server.NewChain(server.ChainConfig{Timeout: time.Minute, Links: []server.ChainLink{
		{Name: "groq", Model: serveTestModel, Label: "Groq", Asker: chainLinkAsker(t, "groq", groq.URL)},
		{Name: "nim", Model: serveTestModel, Label: "NVIDIA", Asker: chainLinkAsker(t, "nim", nim.URL)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(server.Config{Asker: chain, Info: staticInfo{server.Info{Database: "shop", Model: serveTestModel}}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	status, evs := streamAsk(t, ts, "How many orders?")
	if status != 200 {
		t.Fatalf("status %d", status)
	}
	if limited.Load() != 5 || answered.Load() != 1 {
		t.Fatalf("calls: limited provider %d (want 1 + 4 retries), answering provider %d", limited.Load(), answered.Load())
	}
	var switching, done map[string]any
	sqlAt, switchAt := -1, -1
	for i, e := range evs {
		switch e.Type {
		case server.EventStatus:
			if e.Data["kind"] == server.StatusSwitching {
				switching, switchAt = e.Data, i
			}
		case server.EventSQL:
			sqlAt = i
		case server.EventDone:
			done = e.Data
		case server.EventError:
			t.Fatalf("error event: %v", e.Data)
		}
	}
	if switching == nil || switching["message"] != "Groq is busy; trying NVIDIA ("+serveTestModel+")…" {
		t.Fatalf("switching = %v in %s", switching, eventTypes(evs))
	}
	if sqlAt < switchAt {
		t.Errorf("sql before the switch: %s", eventTypes(evs))
	}
	if done["provider"] != "nim" || done["model"] != serveTestModel {
		t.Errorf("done = %v", done)
	}
	if evs[len(evs)-1].Type != server.EventDone {
		t.Errorf("events = %s", eventTypes(evs))
	}
}

func TestPipelineAskerStampsDone(t *testing.T) {
	asker := fakeAsker(t, func() llm.Client { return newScriptedChat(submit("a", "SELECT COUNT(*) FROM orders")) })
	asker.name = "groq"
	var log eventLog
	if err := asker.Ask(context.Background(), "q", log.emit); err != nil {
		t.Fatal(err)
	}
	d := log.ofType(server.EventDone)
	if len(d) != 1 {
		t.Fatalf("done events = %d", len(d))
	}
	if dd := d[0].Data.(server.DoneData); dd.Provider != "groq" || dd.Model != serveTestModel {
		t.Errorf("done = %+v", dd)
	}
}

func chainRT(db, embModel, embURL, model string) *runtimecfg.Runtime {
	return &runtimecfg.Runtime{DatabaseURL: db, Provider: "openai", OpenAIBaseURL: "https://api.groq.com/openai/v1",
		Models: runtimecfg.Models{SQL: model, Embedding: embModel}, EmbeddingBaseURL: embURL}
}

func TestCheckServeLinks(t *testing.T) {
	ok := serveLink{name: "a", rt: chainRT("x.db", "e", "http://localhost:11434/v1", serveTestModel)}
	for name, c := range map[string]struct {
		other  serveLink
		budget float64
		want   string
	}{
		"database":  {serveLink{"b", chainRT("y.db", "e", "http://localhost:11434/v1", serveTestModel)}, 0, "different databases"},
		"embedding": {serveLink{"b", chainRT("x.db", "e2", "http://localhost:11434/v1", serveTestModel)}, 0, "different embedding models"},
		"endpoint":  {serveLink{"b", chainRT("x.db", "e", "http://other:11434/v1", serveTestModel)}, 0, "different embedding endpoints"},
		"unpriced":  {serveLink{"b", chainRT("x.db", "e", "http://localhost:11434/v1/", "never-priced-model")}, 0.3, "no known price"},
	} {
		err := checkServeLinks([]serveLink{ok, c.other}, c.budget)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	// An unpriced model is fine with no daily cap; a trailing slash is the
	// same endpoint.
	if err := checkServeLinks([]serveLink{ok, {"b", chainRT("x.db", "e", "http://localhost:11434/v1/", "never-priced-model")}}, 0); err != nil {
		t.Errorf("no cap: %v", err)
	}
	// Two profiles that price one model differently.
	p1, p2 := chainRT("x.db", "e", "u", "m"), chainRT("x.db", "e", "u", "m")
	p1.Pricing = map[string]llm.Price{"m": {InputPerMTok: 0}}
	p2.Pricing = map[string]llm.Price{"m": {InputPerMTok: 1}}
	if err := checkServeLinks([]serveLink{{"a", p1}, {"b", p2}}, 0); err == nil || !strings.Contains(err.Error(), "differently") {
		t.Errorf("pricing conflict: %v", err)
	}
}

// writeProfile writes a profile under home's .sqllm/profiles.
func writeProfile(t *testing.T, home, name, dbPath, embModel, model string) {
	t.Helper()
	dir := filepath.Join(home, ".sqllm", "profiles")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	y := fmt.Sprintf(`name: %s
database_url: "%s"
provider: openai
openai:
  base_url: https://api.groq.com/openai/v1
embedding:
  provider: openai
  base_url: http://localhost:11434/v1
models:
  intent: %s
  sql: %s
  embedding: %s
pricing:
  %s:
    input_per_mtok: 0
    output_per_mtok: 0
`, name, filepath.ToSlash(dbPath), model, model, embModel, model)
	if err := os.WriteFile(filepath.Join(dir, name+".yaml"), []byte(y), 0o644); err != nil {
		t.Fatal(err)
	}
}

func tempHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SQLLM_API_KEY", "")
	return home
}

// The startup checks run on real profile files (in a temp HOME): a chain over
// different databases or embedding models is refused; zero prices count as
// known, so a daily cap is accepted for free models.
func TestServeChainStartupValidation(t *testing.T) {
	home := tempHome(t)
	dbA := filepath.Join(home, "a.db")
	writeProfile(t, home, "groq", dbA, "nomic", "d6-free-groq")
	writeProfile(t, home, "nim", dbA, "nomic", "d6-free-nim")
	writeProfile(t, home, "otherdb", filepath.Join(home, "b.db"), "nomic", "d6-free-groq")
	writeProfile(t, home, "otheremb", dbA, "bge", "d6-free-groq")
	base := serveOptions{QuestionTimeout: time.Minute, DailyBudgetUSD: 0.3, Ledger: filepath.Join(home, "ledger.jsonl")}

	for profiles, want := range map[string]string{
		"groq,otherdb":  "different databases",
		"groq,otheremb": "different embedding models",
		"groq,missing":  `profile "missing" not found`,
	} {
		o := base
		o.Profiles = profiles
		if err := runServe(context.Background(), o); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", profiles, err, want)
		}
	}

	// A valid free chain passes every check and stops only at the empty
	// schema store, before any port is opened.
	o := base
	o.Profiles = "groq, nim"
	err := runServe(context.Background(), o)
	if err == nil || !strings.Contains(err.Error(), "schema store") {
		t.Fatalf("valid chain: err = %v, want the schema store error", err)
	}
	if !llm.PriceKnown("d6-free-nim") {
		t.Error("zero pricing is not a known price")
	}
	if in, out, ok := llm.PriceFor("d6-free-nim"); !ok || in != 0 || out != 0 {
		t.Errorf("price = %v %v %v", in, out, ok)
	}
}

func TestZeroPricingResolves(t *testing.T) {
	zero := 0.0
	p := &config.Profile{Name: "free", DatabaseURL: "x.db", Provider: "openai",
		OpenAI:    config.OpenAIProfile{BaseURL: "https://integrate.api.nvidia.com/v1"},
		Embedding: config.EmbeddingProfile{Provider: "openai", BaseURL: "http://localhost:11434/v1"},
		Models:    config.Models{Intent: "d6-zero", SQL: "d6-zero", Embedding: "e"},
		Pricing:   map[string]config.ModelPrice{"d6-zero": {InputPerMTok: &zero, OutputPerMTok: &zero}},
	}
	t.Setenv("SQLLM_API_KEY", "")
	rt, err := runtimecfg.ResolveRuntime(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkServeLinks([]serveLink{{"free", rt}}, 0.3); err != nil {
		t.Fatalf("zero pricing refused under a daily cap: %v", err)
	}
	infos := providerInfos([]serveLink{{"free", rt}})
	if len(infos) != 1 || !infos[0].Free || infos[0].Label != "NVIDIA" || infos[0].Model != "d6-zero" || infos[0].Name != "free" {
		t.Errorf("info = %+v", infos)
	}
}

func TestServeProfilesFlags(t *testing.T) {
	ctx := context.Background()
	if err := runServe(ctx, serveOptions{QuestionTimeout: time.Minute, Profile: "a", Profiles: "b,c"}); err == nil || !strings.Contains(err.Error(), "together") {
		t.Errorf("--profile with --profiles: %v", err)
	}
	if err := runServe(ctx, serveOptions{QuestionTimeout: time.Minute, Profiles: "a,a"}); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("repeated profile: %v", err)
	}
	if err := runServe(ctx, serveOptions{QuestionTimeout: time.Minute, Profiles: " , "}); err == nil {
		t.Error("empty --profiles accepted")
	}
	if err := runServe(ctx, serveOptions{QuestionTimeout: time.Minute, Profiles: "a", ProviderCooldown: -time.Second}); err == nil || !strings.Contains(err.Error(), "cooldown") {
		t.Errorf("negative cooldown: %v", err)
	}
	got, err := parseProfileList(" groq, nim ,,openrouter ")
	if err != nil || strings.Join(got, "|") != "groq|nim|openrouter" {
		t.Errorf("parse = %v, %v", got, err)
	}
}

func TestProviderLabel(t *testing.T) {
	for url, want := range map[string]string{
		"https://api.groq.com/openai/v1":                           "Groq",
		"https://integrate.api.nvidia.com/v1":                      "NVIDIA",
		"https://openrouter.ai/api/v1":                             "OpenRouter",
		"https://generativelanguage.googleapis.com/v1beta/openai/": "Gemini",
		"https://api.anyapi.ai/v1":                                 "AnyAPI",
		"https://api.xkiro.com/v1":                                 "xKiro",
		"http://localhost:11434/v1":                                "Local",
		"http://127.0.0.1:8000/v1":                                 "Local",
		"https://api.example.org/v1":                               "Example",
		"":                                                         "the model provider",
	} {
		if got := providerLabel(&runtimecfg.Runtime{Provider: "openai", OpenAIBaseURL: url}); got != want {
			t.Errorf("%q: %q, want %q", url, got, want)
		}
	}
	if got := providerLabel(&runtimecfg.Runtime{Provider: "anthropic"}); got != "Anthropic" {
		t.Errorf("anthropic: %q", got)
	}
}
