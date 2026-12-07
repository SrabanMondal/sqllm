package server

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock is an injected clock for cooldowns.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// failRun fails with kind after a context step, having spent cost; it counts
// its calls.
func failRun(kind ErrorKind, cost float64, calls *atomic.Int32) askFunc {
	return func(_ context.Context, _ string, emit func(Event)) error {
		calls.Add(1)
		emit(Event{Type: EventContext, Data: ContextData{Mode: "whole", Tables: []string{"orders"}}})
		emit(Event{Type: EventDone, Data: DoneData{Turns: 1, CostUSD: cost, InputTokens: 100, OutputTokens: 10}})
		return NewError(kind, "failed: "+string(kind), nil)
	}
}

// okRun answers, counting its calls.
func okRun(cost float64, calls *atomic.Int32) askFunc {
	return func(ctx context.Context, q string, emit func(Event)) error {
		calls.Add(1)
		return scriptedRun(cost)(ctx, q, emit)
	}
}

func newTestChain(t *testing.T, clock *fakeClock, links ...ChainLink) *Chain {
	t.Helper()
	cfg := ChainConfig{Links: links, Timeout: time.Minute, Cooldown: 2 * time.Minute}
	if clock != nil {
		cfg.Now = clock.now
	}
	c, err := NewChain(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func link(name string, a Asker) ChainLink {
	return ChainLink{Name: name, Model: name + "-model", Label: "L-" + name, Asker: a}
}

type collected struct {
	mu  sync.Mutex
	evs []Event
}

func (c *collected) emit(e Event) {
	c.mu.Lock()
	c.evs = append(c.evs, e)
	c.mu.Unlock()
}

func (c *collected) of(typ string) []Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []Event
	for _, e := range c.evs {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

func TestChainFailsOver(t *testing.T) {
	for _, kind := range []ErrorKind{KindBusy, KindLimit, KindProvider} {
		var a, b atomic.Int32
		c := newTestChain(t, nil, link("groq", failRun(kind, 0.001, &a)), link("nim", okRun(0.002, &b)))
		var got collected
		if err := c.Ask(context.Background(), "q", got.emit); err != nil {
			t.Fatalf("%s: err = %v", kind, err)
		}
		if a.Load() != 1 || b.Load() != 1 {
			t.Fatalf("%s: calls %d, %d", kind, a.Load(), b.Load())
		}
		st := got.of(EventStatus)
		if len(st) != 1 {
			t.Fatalf("%s: status events %d", kind, len(st))
		}
		sd := st[0].Data.(StatusData)
		want := "L-groq: " + failReason(kind, "") + "; trying L-nim (nim-model)…"
		if sd.Kind != StatusSwitching || sd.Message != want {
			t.Errorf("%s: status = %+v, want %q", kind, sd, want)
		}
		dones := got.of(EventDone)
		if len(dones) != 1 {
			t.Fatalf("%s: done events %d, want one merged", kind, len(dones))
		}
		d := dones[0].Data.(DoneData)
		if math.Abs(d.CostUSD-0.003) > 1e-12 || d.InputTokens != 1000 || d.OutputTokens != 50 {
			t.Errorf("%s: done = %+v: want both attempts' cost and tokens", kind, d)
		}
		if d.Provider != "nim" || d.Model != "nim-model" || d.Turns != 2 {
			t.Errorf("%s: done = %+v: want the answering provider's", kind, d)
		}
	}
	if failReason(KindBusy, "") != "busy" {
		t.Error(failReason(KindBusy, ""))
	}
}

func TestChainDoesNotFailOverAfterSQLOrOnQueryErrors(t *testing.T) {
	var a, b atomic.Int32
	c := newTestChain(t, nil, link("groq", askFunc(func(_ context.Context, _ string, emit func(Event)) error {
		a.Add(1)
		emit(Event{Type: EventSQL, Data: SQLData{SQL: "SELECT 1"}})
		return NewError(KindBusy, BusyMessage, nil)
	})), link("nim", okRun(0, &b)))
	var got collected
	err := c.Ask(context.Background(), "q", got.emit)
	var ae *AskError
	if !asAskError(err, &ae) || ae.Kind != KindBusy || ae.Message != BusyMessage {
		t.Fatalf("err = %v", err)
	}
	if b.Load() != 0 || len(got.of(EventStatus)) != 0 {
		t.Fatal("switched after sql")
	}

	a.Store(0)
	c = newTestChain(t, nil, link("groq", failRun(KindQuery, 0, &a)), link("nim", okRun(0, &b)))
	if err := c.Ask(context.Background(), "q", func(Event) {}); !asAskError(err, &ae) || ae.Kind != KindQuery {
		t.Fatalf("err = %v", err)
	}
	if b.Load() != 0 {
		t.Fatal("switched on a query error")
	}
}

func asAskError(err error, ae **AskError) bool {
	e, ok := err.(*AskError)
	if ok {
		*ae = e
	}
	return ok
}

func TestChainCooldownSkipAndExpiry(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_000_000, 0)}
	var a, b atomic.Int32
	busy := true
	groq := askFunc(func(ctx context.Context, q string, emit func(Event)) error {
		if busy {
			return failRun(KindBusy, 0, &a)(ctx, q, emit)
		}
		return okRun(0, &a)(ctx, q, emit)
	})
	c := newTestChain(t, clock, link("groq", groq), link("nim", okRun(0, &b)))

	_ = c.Ask(context.Background(), "q", func(Event) {}) // groq busy, nim answers
	if a.Load() != 1 || b.Load() != 1 {
		t.Fatalf("calls %d, %d", a.Load(), b.Load())
	}
	clock.add(time.Minute)
	var got collected
	_ = c.Ask(context.Background(), "q", got.emit)
	if a.Load() != 1 || b.Load() != 2 || len(got.of(EventStatus)) != 0 {
		t.Fatalf("groq was not skipped while cooling: calls %d, %d", a.Load(), b.Load())
	}
	if d := got.of(EventDone)[0].Data.(DoneData); d.Provider != "nim" {
		t.Errorf("done provider = %q", d.Provider)
	}
	clock.add(61 * time.Second) // cooldown over
	busy = false
	_ = c.Ask(context.Background(), "q", func(Event) {})
	if a.Load() != 2 || b.Load() != 2 {
		t.Fatalf("groq not tried again after its cooldown: calls %d, %d", a.Load(), b.Load())
	}
}

func TestChainAllCoolingTriesTheSoonest(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_000_000, 0)}
	var a, b atomic.Int32
	c := newTestChain(t, clock, link("groq", failRun(KindLimit, 0, &a)), link("nim", failRun(KindBusy, 0, &b)))
	err := c.Ask(context.Background(), "q", func(Event) {})
	var ae *AskError
	if !asAskError(err, &ae) || ae.Kind != KindBusy || ae.Message != allFailedMessage {
		t.Fatalf("err = %v", err)
	}
	// Both cool until t+2m; on a tie the first in order goes.
	clock.add(time.Second)
	_ = c.Ask(context.Background(), "q", func(Event) {})
	if a.Load() != 2 || b.Load() != 1 {
		t.Fatalf("calls %d, %d: want only groq (soonest) tried", a.Load(), b.Load())
	}
	// groq failed again at t+1s, so nim (cooling until t+2m) ends first now.
	_ = c.Ask(context.Background(), "q", func(Event) {})
	if a.Load() != 2 || b.Load() != 2 {
		t.Fatalf("calls %d, %d: want only nim tried", a.Load(), b.Load())
	}
}

// The chain is safe under concurrent questions (run with -race).
func TestChainConcurrent(t *testing.T) {
	var a, b atomic.Int32
	c := newTestChain(t, nil, link("groq", failRun(KindBusy, 0, &a)), link("nim", okRun(0, &b)))
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = c.Ask(context.Background(), "q", func(Event) {})
		}()
	}
	wg.Wait()
	if b.Load() != 8 {
		t.Fatalf("nim answered %d of 8", b.Load())
	}
}

// reasonErr is a provider error with a reason code, as llm's errors carry.
type reasonErr string

func (r reasonErr) Error() string          { return "provider: " + string(r) }
func (r reasonErr) ProviderReason() string { return string(r) }

// reasonRun fails like a pipeline asker whose model call failed with reason.
func reasonRun(kind ErrorKind, reason string, calls *atomic.Int32) askFunc {
	return func(_ context.Context, _ string, emit func(Event)) error {
		calls.Add(1)
		emit(Event{Type: EventDone, Data: DoneData{Turns: 1}})
		return NewError(kind, "failed", reasonErr(reason))
	}
}

// Each attempt may use all that is left of the question's time: no share is
// cut off for the providers after it (the per-call limit inside the links
// makes failures fast).
func TestChainAttemptGetsTheTimeLeft(t *testing.T) {
	var shares []time.Duration
	var mu sync.Mutex
	record := func(fail bool) askFunc {
		return func(ctx context.Context, q string, emit func(Event)) error {
			dl, _ := ctx.Deadline()
			mu.Lock()
			shares = append(shares, time.Until(dl))
			mu.Unlock()
			if fail {
				return NewError(KindBusy, BusyMessage, reasonErr(reasonTimeout))
			}
			return scriptedRun(0)(ctx, q, emit)
		}
	}
	c, err := NewChain(ChainConfig{Links: []ChainLink{link("a", record(true)), link("b", record(false))}, Timeout: 400 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	var got collected
	if err := c.Ask(context.Background(), "q", got.emit); err != nil {
		t.Fatal(err)
	}
	if len(shares) != 2 || shares[0] < 350*time.Millisecond || shares[1] < 300*time.Millisecond {
		t.Fatalf("shares = %v: want each about the whole 400ms left", shares)
	}
	if sd := got.of(EventStatus)[0].Data.(StatusData); sd.Message != "L-a: no answer in time; trying L-b (b-model)…" {
		t.Errorf("status = %+v", sd)
	}
}

// The switching message names the reason and the next entry's short model.
func TestChainSwitchMessageNamesReason(t *testing.T) {
	var a, b atomic.Int32
	c := newTestChain(t, nil,
		ChainLink{Name: "groq", Model: "llama", Label: "Groq", Asker: reasonRun(KindBusy, reasonQuota, &a)},
		ChainLink{Name: "or", Model: "google/gemma-4-31b-it:free", Label: "OpenRouter", Asker: okRun(0, &b)})
	var got collected
	if err := c.Ask(context.Background(), "q", got.emit); err != nil {
		t.Fatal(err)
	}
	if sd := got.of(EventStatus)[0].Data.(StatusData); sd.Message != "Groq: daily quota used; trying OpenRouter (gemma-4-31b-it)…" {
		t.Errorf("status = %q", sd.Message)
	}
	if d := got.of(EventDone)[0].Data.(DoneData); d.Model != "google/gemma-4-31b-it:free" {
		t.Errorf("done model = %q: the footer keeps the full id", d.Model)
	}
}

// The cooldown depends on the reason; quota and key failures cool every
// entry of the same profile.
func TestChainCooldownByReason(t *testing.T) {
	for reason, want := range map[string]time.Duration{
		reasonQuota:       time.Hour,
		reasonAuth:        time.Hour,
		reasonNotFound:    time.Hour,
		reasonTooLarge:    10 * time.Minute,
		reasonBadRequest:  10 * time.Minute,
		reasonRateLimited: 2 * time.Minute,
		reasonBusy:        2 * time.Minute,
		reasonTimeout:     2 * time.Minute,
	} {
		clock := &fakeClock{t: time.Unix(1_000_000, 0)}
		var a, b, n atomic.Int32
		c := newTestChain(t, clock,
			ChainLink{Name: "groq", Model: "m1", Asker: reasonRun(KindProvider, reason, &a)},
			ChainLink{Name: "groq", Model: "m2", Asker: okRun(0, &b)},
			ChainLink{Name: "nim", Model: "m3", Asker: okRun(0, &n)})
		if err := c.Ask(context.Background(), "q", func(Event) {}); err != nil {
			t.Fatalf("%s: %v", reason, err)
		}
		if got := c.until[0].Sub(clock.now()); got != want {
			t.Errorf("%s: cooldown %s, want %s", reason, got, want)
		}
		shared := reason == reasonQuota || reason == reasonAuth
		if cooled := !c.until[1].IsZero(); cooled != shared {
			t.Errorf("%s: same-profile entry cooled = %t, want %t", reason, cooled, shared)
		}
		if shared && n.Load() != 1 || !shared && b.Load() != 1 {
			t.Errorf("%s: calls %d %d %d", reason, a.Load(), b.Load(), n.Load())
		}
		// Still skipped just before the end, tried again after it.
		clock.add(want - time.Second)
		_ = c.Ask(context.Background(), "q", func(Event) {})
		if a.Load() != 1 {
			t.Errorf("%s: retried while cooling", reason)
		}
		clock.add(2 * time.Second)
		_ = c.Ask(context.Background(), "q", func(Event) {})
		if a.Load() != 2 {
			t.Errorf("%s: not retried after the cooldown", reason)
		}
	}
	// A provider error with no reason does not cool.
	c := newTestChain(t, nil, link("a", failRun(KindProvider, 0, new(atomic.Int32))), link("b", okRun(0, new(atomic.Int32))))
	_ = c.Ask(context.Background(), "q", func(Event) {})
	if !c.until[0].IsZero() {
		t.Error("plain provider error cooled the link")
	}
}

// At most MaxAttempts entries are tried for one question.
func TestChainMaxAttempts(t *testing.T) {
	var calls atomic.Int32
	var links []ChainLink
	for i := 0; i < 10; i++ {
		links = append(links, ChainLink{Name: "p", Model: string(rune('a' + i)), Asker: reasonRun(KindBusy, reasonBusy, &calls)})
	}
	c, err := NewChain(ChainConfig{Links: links, Timeout: time.Minute, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	var got collected
	err = c.Ask(context.Background(), "q", got.emit)
	var ae *AskError
	if !asAskError(err, &ae) || ae.Message != allFailedMessage {
		t.Fatalf("err = %v", err)
	}
	if calls.Load() != 3 || len(got.of(EventStatus)) != 2 {
		t.Fatalf("calls = %d, switches = %d: want 3 attempts", calls.Load(), len(got.of(EventStatus)))
	}
	if d, _ := NewChain(ChainConfig{Links: links}); d.maxAttempts != DefaultMaxAttempts {
		t.Errorf("default max attempts = %d", d.maxAttempts)
	}
}

// Every provider failing ends in the recorded answer, charged only the live
// costs, with no recording of it.
func TestChainThenRecordedFallback(t *testing.T) {
	var a, b atomic.Int32
	chain := newTestChain(t, nil, link("groq", failRun(KindBusy, 0.001, &a)), link("nim", failRun(KindLimit, 0.002, &b)))
	path := filepath.Join(t.TempDir(), "rec.json")
	rec, err := NewRecorder(chain, fixedInfo{Database: "shop"}, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	ledger := newLedger(t, 1)
	ts := newTestServer(t, Config{Asker: newFallback(t, rec), Ledger: ledger})
	_, evs := ask(t, ts, recordedQ)
	if types(evs) != "context,status,context,status,context,sql,result,present,done" {
		t.Fatalf("events %s", types(evs))
	}
	if sd := lastStatus(t, evs); sd.Kind != StatusFallback {
		t.Errorf("last status = %+v", sd)
	}
	if spent, _ := ledger.Status(); math.Abs(spent-0.003) > 1e-12 {
		t.Errorf("ledger spent = %v, want both live attempts (0.003)", spent)
	}
	if a.Load() != 1 || b.Load() != 1 {
		t.Errorf("calls %d, %d", a.Load(), b.Load())
	}
}

// The recorder keeps only the answering attempt and notes its provider.
func TestRecorderNotesProvider(t *testing.T) {
	var a, b atomic.Int32
	nim := askFunc(func(ctx context.Context, q string, emit func(Event)) error {
		b.Add(1)
		emit(Event{Type: EventSQL, Data: SQLData{SQL: "SELECT COUNT(*) FROM orders"}})
		emit(Event{Type: EventResult, Data: ResultData{Columns: []string{"n"}, Rows: [][]string{{"25"}}}})
		emit(Event{Type: EventDone, Data: DoneData{Turns: 1, Provider: "nim", Model: "nim-model"}})
		return nil
	})
	chain := newTestChain(t, nil, link("groq", failRun(KindBusy, 0, &a)), link("nim", nim))
	path := filepath.Join(t.TempDir(), "rec.json")
	info := fixedInfo{Database: "shop", Model: "groq-model", Providers: []ProviderInfo{{Name: "groq", Model: "groq-model", Label: "Groq"}}}
	rec, err := NewRecorder(chain, info, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.Ask(context.Background(), recordedQ, func(Event) {}); err != nil {
		t.Fatal(err)
	}
	r, err := LoadReplay(path)
	if err != nil {
		t.Fatal(err)
	}
	ans := r.answers[questionKey(recordedQ)]
	if ans.Provider != "nim" || ans.Model != "nim-model" {
		t.Errorf("answer provider %q model %q", ans.Provider, ans.Model)
	}
	var kinds []string
	for _, e := range ans.Events {
		kinds = append(kinds, e.Type)
	}
	if len(kinds) != 3 || kinds[0] != EventSQL || kinds[2] != EventDone {
		t.Errorf("recorded events %v: want only the answering attempt's", kinds)
	}
	if in := r.Info(); len(in.Providers) != 1 || in.Providers[0].Label != "Groq" {
		t.Errorf("recorded info providers = %+v", in.Providers)
	}
}

// done carries provider and model to the client; /api/info lists the chain.
func TestDoneAndInfoProviderFields(t *testing.T) {
	var a, b atomic.Int32
	chain := newTestChain(t, nil, link("groq", failRun(KindBusy, 0, &a)), link("nim", okRun(0, &b)))
	info := fixedInfo{Database: "shop", Tables: 2, Model: "groq-model", Privacy: "samples", Providers: []ProviderInfo{
		{Name: "groq", Model: "groq-model", Label: "Groq", Free: true},
		{Name: "nim", Model: "nim-model", Label: "NVIDIA", Free: true},
	}}
	ts := newTestServer(t, Config{Asker: chain, Info: info})
	_, evs := ask(t, ts, "q")
	d := dataOf[DoneData](t, evs, EventDone)
	if d.Provider != "nim" || d.Model != "nim-model" {
		t.Errorf("done = %+v", d)
	}
	if sd := dataOf[StatusData](t, evs, EventStatus); sd.Kind != StatusSwitching {
		t.Errorf("status = %+v", sd)
	}

	resp, err := http.Get(ts.URL + "/api/info")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	if raw["model"] != "groq-model" {
		t.Errorf("model = %v: the first provider's model stays in model", raw["model"])
	}
	ps, _ := raw["providers"].([]any)
	if len(ps) != 2 {
		t.Fatalf("providers = %v", raw["providers"])
	}
	p1 := ps[1].(map[string]any)
	if p1["name"] != "nim" || p1["model"] != "nim-model" || p1["label"] != "NVIDIA" || p1["free"] != true {
		t.Errorf("providers[1] = %v", p1)
	}
}

func TestNewChainChecks(t *testing.T) {
	if _, err := NewChain(ChainConfig{}); err == nil {
		t.Error("empty chain accepted")
	}
	if _, err := NewChain(ChainConfig{Links: []ChainLink{{Name: "a"}}}); err == nil {
		t.Error("link with no Asker accepted")
	}
	c, err := NewChain(ChainConfig{Links: []ChainLink{{Name: "a", Asker: scriptedRun(0)}}})
	if err != nil || c.links[0].Label != "a" || c.cooldown != DefaultProviderCooldown {
		t.Errorf("defaults: %v %+v", err, c)
	}
}
