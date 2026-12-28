package runtime

import (
	"strings"
	"testing"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/llm"
	"gopkg.in/yaml.v3"
)

const anthropicProfileYAML = `
name: claude
database_url: ./shop.db
provider: anthropic
anthropic:
  api_key_env: ANTHROPIC_API_KEY
  effort: ""
embedding:
  provider: openai
  base_url: http://localhost:11434/v1
  api_key_env: ""
models:
  intent: claude-haiku-5-5
  sql: claude-haiku-5-5
  embedding: qwen3-embedding:0.6b
`

const openAIProfileYAML = `
name: router
database_url: ./shop.db
provider: openai
openai:
  base_url: http://127.0.0.1:31415/v1
  api_key_env: SQLLM_API_KEY
embedding:
  provider: openai
  base_url: http://localhost:11434/v1
  api_key_env: ""
models:
  intent: some-chat-model
  sql: some-chat-model
  embedding: qwen3-embedding:0.6b
`

func isolateHome(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
}

func parseProfile(t *testing.T, text string) *config.Profile {
	t.Helper()
	var p config.Profile
	if err := yaml.Unmarshal([]byte(text), &p); err != nil {
		t.Fatal(err)
	}
	return &p
}

func TestResolveAnthropicProfileWithLocalEmbeddings(t *testing.T) {
	isolateHome(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-test")

	rt, err := ResolveRuntime(parseProfile(t, anthropicProfileYAML))
	if err != nil {
		t.Fatal(err)
	}
	if rt.Provider != "anthropic" || rt.AnthropicKey != "sk-test" || rt.EmbeddingBaseURL != "http://localhost:11434/v1" || rt.EmbeddingKey != "" {
		t.Fatalf("runtime = %+v", rt)
	}
	cfg := rt.ClientConfig(rt.Models.SQL, "sys", nil, nil)
	if cfg.Provider != llm.ProviderAnthropic || cfg.EmbeddingProvider != llm.ProviderOpenAI || cfg.EmbeddingBaseURL != rt.EmbeddingBaseURL {
		t.Fatalf("config = %+v", cfg)
	}
	if _, err := llm.NewClient(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestResolvePrivacy(t *testing.T) {
	isolateHome(t)
	t.Setenv("SQLLM_API_KEY", "k")
	rt, err := ResolveRuntime(parseProfile(t, openAIProfileYAML))
	if err != nil || rt.Privacy != "samples" {
		t.Fatalf("default privacy: %v %v", rt, err)
	}
	rt, err = ResolveRuntime(parseProfile(t, openAIProfileYAML+"privacy: shape\n"))
	if err != nil || rt.Privacy != "shape" {
		t.Fatalf("shape privacy: %v %v", rt, err)
	}
	if _, err := ResolveRuntime(parseProfile(t, openAIProfileYAML+"privacy: all\n")); err == nil {
		t.Fatal("unknown privacy mode accepted")
	}
}

func TestResolvePricing(t *testing.T) {
	isolateHome(t)
	t.Setenv("SQLLM_API_KEY", "k")
	const priced = openAIProfileYAML + `pricing:
  rt-test-priced-model:
    input_per_mtok: 0.5
    output_per_mtok: 3
  rt-test-cached-model:
    input_per_mtok: 1
    output_per_mtok: 2
    cached_input_per_mtok: 0.1
`
	rt, err := ResolveRuntime(parseProfile(t, priced))
	if err != nil {
		t.Fatal(err)
	}
	if p := rt.Pricing["rt-test-priced-model"]; p != (llm.Price{InputPerMTok: 0.5, OutputPerMTok: 3, CachedInputPerMTok: 0.5}) {
		t.Errorf("priced = %+v (cached input defaults to input)", p)
	}
	if p := rt.Pricing["rt-test-cached-model"]; p.CachedInputPerMTok != 0.1 {
		t.Errorf("cached = %+v", p)
	}
	if !llm.PriceKnown("rt-test-priced-model") || llm.PriceKnown("some-chat-model") {
		t.Error("PriceKnown must follow the profile's pricing")
	}
	if got := llm.EstimateCost("rt-test-priced-model", 1e6, 1e6, false); got != 3.5 {
		t.Errorf("cost = %v", got)
	}

	for _, bad := range []string{
		"pricing:\n  m:\n    input_per_mtok: 1\n",
		"pricing:\n  m:\n    input_per_mtok: -1\n    output_per_mtok: 1\n",
	} {
		if _, err := ResolveRuntime(parseProfile(t, openAIProfileYAML+bad)); err == nil {
			t.Errorf("accepted bad pricing %q", bad)
		}
	}
}

func TestResolveOpenAIProfile(t *testing.T) {
	isolateHome(t)
	t.Setenv("SQLLM_API_KEY", "router-key")

	rt, err := ResolveRuntime(parseProfile(t, openAIProfileYAML))
	if err != nil {
		t.Fatal(err)
	}
	if rt.OpenAIBaseURL != "http://127.0.0.1:31415/v1" || rt.OpenAIKey != "router-key" || rt.OpenAIKeySource != "SQLLM_API_KEY" {
		t.Fatalf("runtime = %+v", rt)
	}
	meter := llm.NewMeter()
	rt.Meter = meter
	if cfg := rt.ClientConfig("m", "", nil, nil); cfg.Meter != meter || cfg.APIKey != "router-key" {
		t.Fatalf("config = %+v", cfg)
	}

	// A named key variable that is empty is an error.
	t.Setenv("SQLLM_API_KEY", "")
	if _, err := ResolveRuntime(parseProfile(t, openAIProfileYAML)); err == nil || !strings.Contains(err.Error(), "SQLLM_API_KEY") {
		t.Fatalf("want empty-key error, got %v", err)
	}
	// No key variable named: a local server with no key is fine.
	p := parseProfile(t, openAIProfileYAML)
	p.OpenAI.APIKeyEnv = ""
	rt, err = ResolveRuntime(p)
	if err != nil || rt.OpenAIKey != "" {
		t.Fatalf("keyless openai: rt=%+v err=%v", rt, err)
	}
}

func TestResolveRejectsRemovedProvidersWithHint(t *testing.T) {
	isolateHome(t)
	t.Setenv("SQLLM_API_KEY", "k")

	for _, old := range []string{"ollama", "openrouter"} {
		p := parseProfile(t, openAIProfileYAML)
		p.Provider = old
		_, err := ResolveRuntime(p)
		if err == nil || !strings.Contains(err.Error(), "was removed") || !strings.Contains(err.Error(), `provider "openai"`) {
			t.Errorf("provider %s: got %v", old, err)
		}
	}

	p := parseProfile(t, openAIProfileYAML)
	p.Embedding.Provider = "ollama"
	p.Embedding.BaseURL = "http://localhost:11434"
	if _, err := ResolveRuntime(p); err == nil || !strings.Contains(err.Error(), "/v1") {
		t.Errorf("embedding ollama: got %v", err)
	}

	p = parseProfile(t, openAIProfileYAML)
	p.Embedding = config.EmbeddingProfile{}
	if _, err := ResolveRuntime(p); err == nil || !strings.Contains(err.Error(), "embedding") {
		t.Errorf("missing embedding: got %v", err)
	}
}

func TestDatabaseURLFromEnvironment(t *testing.T) {
	isolateHome(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-test")
	text := strings.Replace(anthropicProfileYAML, "database_url: ./shop.db", "database_url_env: SHOP_DB_URL\nmetadata_path: demo/shop-meta.db", 1)

	t.Setenv("SHOP_DB_URL", "")
	if _, err := ResolveRuntime(parseProfile(t, text)); err == nil || !strings.Contains(err.Error(), "SHOP_DB_URL") {
		t.Fatalf("empty variable: err = %v", err)
	}

	t.Setenv("SHOP_DB_URL", "postgres://reader:secret@h/shop")
	rt, err := ResolveRuntime(parseProfile(t, text))
	if err != nil {
		t.Fatal(err)
	}
	if rt.DatabaseURL != "postgres://reader:secret@h/shop" || rt.MetadataPath != "demo/shop-meta.db" {
		t.Fatalf("url %q, metadata %q", rt.DatabaseURL, rt.MetadataPath)
	}

	if _, err := ResolveRuntime(parseProfile(t, text+"database_url: ./shop.db\n")); err == nil || !strings.Contains(err.Error(), "both") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("both set: err = %v", err)
	}
}

func TestListPricingIsShownButNotCharged(t *testing.T) {
	isolateHome(t)
	t.Setenv("SQLLM_API_KEY", "k")
	text := strings.ReplaceAll(openAIProfileYAML, "some-chat-model", "list-price-model") + `pricing:
  "*": {input_per_mtok: 0, output_per_mtok: 0}
list_pricing:
  list-price-model: {input_per_mtok: 0.30, output_per_mtok: 2.50, cached_input_per_mtok: 0.03}
`
	rt, err := ResolveRuntime(parseProfile(t, text))
	if err != nil {
		t.Fatal(err)
	}
	u := llm.Usage{InputTokens: 10_000, CacheReadTokens: 10_000, OutputTokens: 1_000}
	if got := rt.ListPricing["list-price-model"].Cost(u); got < 0.00579 || got > 0.00581 {
		t.Fatalf("list cost = %v, want 0.0058", got)
	}
	if got := llm.EstimateUsageCost("list-price-model", u, false); got != 0 {
		t.Fatalf("a free model was charged %v", got)
	}

	bad := strings.Replace(text, "output_per_mtok: 2.50, ", "", 1)
	if _, err := ResolveRuntime(parseProfile(t, bad)); err == nil || !strings.Contains(err.Error(), "list_pricing") {
		t.Fatalf("missing price: err = %v", err)
	}
}
