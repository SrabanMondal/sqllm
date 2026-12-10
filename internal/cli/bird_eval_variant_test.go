package cli

import (
	"testing"

	"github.com/SrabanMondal/text2sql/internal/bench"
	"github.com/SrabanMondal/text2sql/internal/db"
)

func defaultBirdOpts() birdEvalOptions {
	return birdEvalOptions{
		Evidence:      true,
		Profiles:      true,
		ContextBudget: DefaultContextBudget,
		Privacy:       db.PrivacySamples,
		Agent: AgentBudget{
			MaxTurns:   DefaultAgentMaxTurns,
			MaxCostUSD: DefaultAgentMaxCostUSD,
			MaxWall:    DefaultAgentMaxWall,
		},
	}
}

func TestVariantDefaultsKeepOldKeys(t *testing.T) {
	o := defaultBirdOpts()
	for _, m := range []AskPipelineMode{AskModeAgent, AskModeRouted, AskModeFullSchema, AskModeLegacyAgent} {
		if v := o.variant(m); v != "" {
			t.Fatalf("%s: default settings should give an empty variant, got %q", m, v)
		}
		old := birdCaseResult{Mode: string(m), QuestionID: 7, Evidence: true, Model: "m"}
		if o.caseKey(m, 7, "m") != old.key() {
			t.Fatalf("%s: default run should resume a result written without a variant", m)
		}
	}
}

func TestVariantFolderFirst(t *testing.T) {
	on := defaultBirdOpts()
	on.Folder = true
	first := on
	first.Agent.FolderFirst = true
	if on.variant(AskModeAgent) != "folder=on" || first.variant(AskModeAgent) != "folder=first" {
		t.Fatalf("variants: on %q, first %q", on.variant(AskModeAgent), first.variant(AskModeAgent))
	}
}

func TestVariantSQLGuide(t *testing.T) {
	g := defaultBirdOpts()
	g.Agent.SQLGuide = true
	if v := g.variant(AskModeAgent); v != "guide=on" {
		t.Fatalf("variant %q", v)
	}
	if g.caseKey(AskModeAgent, 7, "m") == defaultBirdOpts().caseKey(AskModeAgent, 7, "m") {
		t.Fatal("guide run should not resume the default run's results")
	}
}

// Spider 2.0 ids reuse BIRD's numbers (local002 → 2): the dataset keeps them apart.
func TestVariantDataset(t *testing.T) {
	s2 := defaultBirdOpts()
	s2.Dataset = "spider2-lite"
	if v := s2.variant(AskModeAgent); v != "dataset=spider2-lite" {
		t.Fatalf("variant %q", v)
	}
	if s2.caseKey(AskModeAgent, 2, "m") == defaultBirdOpts().caseKey(AskModeAgent, 2, "m") {
		t.Fatal("spider2-lite task 2 shares a key with BIRD question 2")
	}
	bird := defaultBirdOpts()
	bird.Dataset = "bird"
	if bird.variant(AskModeAgent) != "" {
		t.Fatal("explicit --dataset bird should keep the old keys")
	}
}

func TestVariantSeparatesSettings(t *testing.T) {
	base := defaultBirdOpts()
	unmasked := base
	unmasked.Privacy = db.PrivacySamplesUnmasked
	noProfiles := base
	noProfiles.Profiles = false
	bigger := base
	bigger.ContextBudget = 16000
	turns := base
	turns.Agent.MaxTurns = 5

	for _, o := range []birdEvalOptions{unmasked, noProfiles, bigger, turns} {
		if o.caseKey(AskModeAgent, 7, "m") == base.caseKey(AskModeAgent, 7, "m") {
			t.Fatalf("agent key should change with settings %q", o.variant(AskModeAgent))
		}
	}
	// settings a mode does not use leave its key alone
	if turns.caseKey(AskModeRouted, 7, "m") != base.caseKey(AskModeRouted, 7, "m") {
		t.Fatal("agent turns should not change the routed key")
	}
	if bigger.caseKey(AskModeFullSchema, 7, "m") != base.caseKey(AskModeFullSchema, 7, "m") {
		t.Fatal("context budget should not change the full_schema key")
	}
	if unmasked.caseKey(AskModeLegacyAgent, 7, "m") != base.caseKey(AskModeLegacyAgent, 7, "m") {
		t.Fatal("privacy should not change the legacy_agent key")
	}
}

func TestFilterKeepsOnlyThisRunsVariant(t *testing.T) {
	o := defaultBirdOpts()
	o.Modes = []AskPipelineMode{AskModeAgent}
	o.Privacy = db.PrivacySamplesUnmasked
	results := []birdCaseResult{
		{Mode: "agent", QuestionID: 1, Evidence: true, Model: "m", Status: birdIncorrect},
		{Mode: "agent", QuestionID: 1, Evidence: true, Model: "m", Variant: "privacy=samples-unmasked", Status: birdCorrect},
	}
	got := filterBirdResults(results, []bench.Question{{ID: "1"}}, o, "m")
	if len(got) != 1 || got[0].Status != birdCorrect {
		t.Fatalf("want only the unmasked run's result, got %+v", got)
	}
}
