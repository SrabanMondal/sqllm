package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// stepClock advances by step on every call.
func stepClock(step time.Duration) func() time.Time {
	t := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	return func() time.Time {
		t = t.Add(step)
		return t
	}
}

func TestRecordRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "recorded.json")
	info := fixedInfo{Database: "shop", Tables: 1013, Model: "m", Privacy: "samples"}
	rec, err := NewRecorder(scriptedRun(0.0031), info, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	rec.now = stepClock(200 * time.Millisecond)

	// Live: the recorder sits between the server and the real asker.
	live := newTestServer(t, Config{Asker: rec, Info: info})
	_, liveEvents := ask(t, live, "How many orders?")
	if got := types(liveEvents); got != "context,tool,sql,result,present,done" {
		t.Fatalf("live events = %s", got)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f ReplayFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if f.Info.Tables != 1013 || f.Info.Database != "shop" || len(f.Info.Examples) != 1 || f.Info.Examples[0] != "How many orders?" {
		t.Errorf("info = %+v", f.Info)
	}
	if len(f.Answers) != 1 || len(f.Answers[0].Events) != 5 {
		t.Fatalf("answers = %+v", f.Answers)
	}
	for i, e := range f.Answers[0].Events {
		if e.DelayMs != 200 {
			t.Errorf("event %d delay = %d, want 200", i, e.DelayMs)
		}
	}

	// Replay: the same events come back.
	r, err := LoadReplay(path)
	if err != nil {
		t.Fatal(err)
	}
	ns := &noSleep{}
	r.Sleep = ns.sleep
	_, replayed := ask(t, replayServer(t, r), "how many orders?")
	if !reflect.DeepEqual(liveEvents, replayed) {
		t.Fatalf("replayed events differ:\nlive   %v\nreplay %v", liveEvents, replayed)
	}
	if len(ns.waits) != 5 || ns.waits[0] != 200*time.Millisecond {
		t.Errorf("waits = %v", ns.waits)
	}
}

func TestRecordReplacesAndSkipsFailures(t *testing.T) {
	path := filepath.Join(t.TempDir(), "recorded.json")
	info := fixedInfo{Database: "shop", Tables: 2}
	// An existing file keeps its note and answers.
	seed := ReplayFile{Note: "keep me", Answers: []ReplayAnswer{{Question: "Old question"}}}
	b, _ := json.Marshal(seed)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}

	fail := askFunc(func(_ context.Context, _ string, emit func(Event)) error {
		emit(Event{Type: EventSQL, Data: SQLData{SQL: "SELECT x"}})
		return NewError(KindQuery, "The query failed", errors.New("no such column"))
	})
	costs := map[string]float64{"How many orders?": 0.001, " how many ORDERS? ": 0.003}
	asker := askFunc(func(ctx context.Context, q string, emit func(Event)) error {
		if q == "Broken" {
			return fail(ctx, q, emit)
		}
		return scriptedRun(costs[q])(ctx, q, emit)
	})
	rec, err := NewRecorder(asker, info, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, q := range []string{"How many orders?", "Broken", " how many ORDERS? "} {
		_ = rec.Ask(ctx, q, func(Event) {})
	}

	r, err := LoadReplay(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Questions(); !reflect.DeepEqual(got, []string{"Old question", "how many ORDERS?"}) {
		t.Fatalf("questions = %q", got)
	}
	raw, _ := os.ReadFile(path)
	var f ReplayFile
	_ = json.Unmarshal(raw, &f)
	if f.Note != "keep me" {
		t.Errorf("note = %q", f.Note)
	}
	var done DoneData
	_ = json.Unmarshal(f.Answers[1].Events[4].Data, &done)
	if done.CostUSD != 0.003 {
		t.Errorf("kept cost %v, want the later run's 0.003", done.CostUSD)
	}
	if matches, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "*.tmp")); len(matches) != 0 {
		t.Errorf("temporary files left: %v", matches)
	}
}

func TestRecorderRejectsAFileThatIsNotAReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.json")
	_ = os.WriteFile(path, []byte("not json"), 0o644)
	if _, err := NewRecorder(scriptedRun(0), fixedInfo{}, path, nil); err == nil {
		t.Fatal("no error")
	}
}
