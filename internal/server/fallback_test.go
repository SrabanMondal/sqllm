package server

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

const recordedQ = "How many orders?"

// recordedReplay holds one recorded answer whose done event claims a cost
// that must never be charged.
func recordedReplay(t *testing.T) *Replay {
	t.Helper()
	ev := func(typ string, v any, delay int64) ReplayEvent {
		b, _ := json.Marshal(v)
		return ReplayEvent{Type: typ, Data: b, DelayMs: delay}
	}
	r, err := NewReplay(ReplayFile{Answers: []ReplayAnswer{{Question: recordedQ, Events: []ReplayEvent{
		ev(EventContext, ContextData{Mode: "whole", Tables: []string{"orders"}, Tokens: 10}, 5),
		ev(EventSQL, SQLData{SQL: "SELECT COUNT(*) FROM orders"}, 5),
		ev(EventResult, ResultData{Columns: []string{"n"}, Rows: [][]string{{"25"}}}, 5),
		ev(EventDone, DoneData{Turns: 1, ToolCalls: 1, CostUSD: 0.5, InputTokens: 900, OutputTokens: 40, LatencyMs: 3000}, 5),
	}}}})
	if err != nil {
		t.Fatal(err)
	}
	r.Sleep = (&noSleep{}).sleep
	return r
}

// busyRun fails like a busy provider after some steps (and an SQL event
// first when afterSQL), having spent liveCost.
func busyRun(liveCost float64, afterSQL bool, calls *atomic.Int32) askFunc {
	return func(_ context.Context, _ string, emit func(Event)) error {
		if calls != nil {
			calls.Add(1)
		}
		emit(Event{Type: EventContext, Data: ContextData{Mode: "whole", Tables: []string{"orders"}, Tokens: 10}})
		emit(Event{Type: EventStatus, Data: StatusData{Kind: StatusRetrying, Message: "The model is busy; retrying (1 of 4)…"}})
		if afterSQL {
			emit(Event{Type: EventSQL, Data: SQLData{SQL: "SELECT 1"}})
		}
		emit(Event{Type: EventDone, Data: DoneData{Turns: 1, CostUSD: liveCost}})
		return NewError(KindBusy, BusyMessage, nil)
	}
}

func newFallback(t *testing.T, live Asker) *Fallback {
	t.Helper()
	f, err := NewFallback(live, recordedReplay(t))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func dataOf[T any](t *testing.T, evs []sseEvent, typ string) T {
	t.Helper()
	var v T
	for _, e := range evs {
		if e.Type == typ {
			if err := json.Unmarshal([]byte(e.Data), &v); err != nil {
				t.Fatal(err)
			}
			return v
		}
	}
	t.Fatalf("no %s event in %s", typ, types(evs))
	return v
}

func lastStatus(t *testing.T, evs []sseEvent) StatusData {
	t.Helper()
	var sd StatusData
	found := false
	for _, e := range evs {
		if e.Type == EventStatus {
			_ = json.Unmarshal([]byte(e.Data), &sd)
			found = true
		}
	}
	if !found {
		t.Fatalf("no status event in %s", types(evs))
	}
	return sd
}

func TestFallbackOnBusy(t *testing.T) {
	ledger := newLedger(t, 1)
	ts := newTestServer(t, Config{Asker: newFallback(t, busyRun(0.001, false, nil)), Ledger: ledger})
	resp, evs := ask(t, ts, "  how many ORDERS? ")
	if resp.StatusCode != 200 || types(evs) != "context,status,status,context,sql,result,present,done" {
		t.Fatalf("status %d, events %s", resp.StatusCode, types(evs))
	}
	if sd := lastStatus(t, evs); sd.Kind != StatusFallback || sd.Message == "" {
		t.Errorf("status = %+v", sd)
	}
	done := dataOf[DoneData](t, evs, EventDone)
	if done.CostUSD != 0.001 || done.Turns != 1 || done.LatencyMs != 3000 {
		t.Errorf("done = %+v: want the live cost with the recorded steps", done)
	}
	if spent, _ := ledger.Status(); math.Abs(spent-0.001) > 1e-12 {
		t.Errorf("ledger spent = %v, want only the live 0.001", spent)
	}
}

func TestNoFallbackForUnknownQuestionOrAfterSQL(t *testing.T) {
	for name, c := range map[string]struct {
		q        string
		afterSQL bool
	}{
		"unknown question": {"Something never recorded", false},
		"after sql":        {recordedQ, true},
	} {
		ts := newTestServer(t, Config{Asker: newFallback(t, busyRun(0.001, c.afterSQL, nil))})
		_, evs := ask(t, ts, c.q)
		if e := errorOf(t, evs); e.Kind != KindBusy || e.Message != BusyMessage {
			t.Errorf("%s: error = %+v", name, e)
		}
		if lastStatus(t, evs).Kind != StatusRetrying {
			t.Errorf("%s: a fallback was played: %s", name, types(evs))
		}
		if evs[len(evs)-1].Type != EventDone || dataOf[DoneData](t, evs, EventDone).CostUSD != 0.001 {
			t.Errorf("%s: done = %v", name, evs[len(evs)-1])
		}
	}
}

func TestFallbackOnBudgetRefusal(t *testing.T) {
	var calls atomic.Int32
	ledger := newLedger(t, 0.01) // less than one reservation
	ts := newTestServer(t, Config{Asker: newFallback(t, busyRun(0, false, &calls)), Ledger: ledger, ReserveUSD: 0.02})
	resp, evs := ask(t, ts, recordedQ)
	if resp.StatusCode != 200 || types(evs) != "status,context,sql,result,present,done" {
		t.Fatalf("status %d, events %s", resp.StatusCode, types(evs))
	}
	if sd := lastStatus(t, evs); sd.Kind != StatusFallback {
		t.Errorf("status = %+v", sd)
	}
	if calls.Load() != 0 {
		t.Error("the live asker ran")
	}
	if dataOf[DoneData](t, evs, EventDone).CostUSD != 0 {
		t.Error("the recorded cost was reported")
	}
	if spent, _ := ledger.Status(); spent != 0 {
		t.Errorf("ledger spent = %v", spent)
	}

	// A question with no recording is still refused.
	resp, evs = ask(t, ts, "Something never recorded")
	if resp.StatusCode != http.StatusTooManyRequests || errorOf(t, evs).Kind != KindBudget {
		t.Fatalf("status %d, events %s", resp.StatusCode, types(evs))
	}
}

func TestFallbackOnLimit(t *testing.T) {
	ts := newTestServer(t, Config{Asker: newFallback(t, scriptedRun(0.001)), PerIPPerHour: 1})
	if _, evs := ask(t, ts, recordedQ); types(evs) != "context,tool,sql,result,present,done" {
		t.Fatalf("live run: %s", types(evs))
	}
	resp, evs := ask(t, ts, recordedQ)
	if resp.StatusCode != 200 || types(evs) != "status,context,sql,result,present,done" || lastStatus(t, evs).Kind != StatusFallback {
		t.Fatalf("status %d, events %s", resp.StatusCode, types(evs))
	}
	resp, evs = ask(t, ts, "Something never recorded")
	if resp.StatusCode != http.StatusTooManyRequests || errorOf(t, evs).Kind != KindLimit {
		t.Fatalf("status %d, events %s", resp.StatusCode, types(evs))
	}
}

func TestRecorderSkipsFallbacksAndStatus(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rec.json")
	info := fixedInfo{Database: "shop"}

	// Fallback outside the recorder: the busy live run fails, so nothing is
	// recorded, and the fallback answer never reaches the recorder.
	rec, err := NewRecorder(busyRun(0, false, nil), info, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := newTestServer(t, Config{Asker: newFallback(t, rec)})
	if _, evs := ask(t, ts, recordedQ); lastStatus(t, evs).Kind != StatusFallback {
		t.Fatalf("no fallback: %s", types(evs))
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a fallback answer was recorded (stat: %v)", err)
	}

	// A recorder outside a fallback skips the run too.
	rec, err = NewRecorder(newFallback(t, busyRun(0, false, nil)), info, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.Ask(context.Background(), recordedQ, func(Event) {}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("a fallback answer was recorded by an outer recorder")
	}

	// A live answer after retries is recorded without its retry notes.
	retried := askFunc(func(ctx context.Context, q string, emit func(Event)) error {
		emit(Event{Type: EventStatus, Data: StatusData{Kind: StatusRetrying, Message: "retrying"}})
		return scriptedRun(0.001)(ctx, q, emit)
	})
	rec, err = NewRecorder(retried, info, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	var passed []string
	_ = rec.Ask(context.Background(), recordedQ, func(e Event) { passed = append(passed, e.Type) })
	if passed[0] != EventStatus {
		t.Errorf("status not passed on: %v", passed)
	}
	r, err := LoadReplay(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range r.answers[questionKey(recordedQ)].Events {
		if e.Type == EventStatus {
			t.Fatal("a retry status was recorded")
		}
	}
}

// Status events reach the client as they are.
func TestStatusEventsAreStreamed(t *testing.T) {
	asker := askFunc(func(ctx context.Context, q string, emit func(Event)) error {
		emit(Event{Type: EventStatus, Data: StatusData{Kind: StatusRetrying, Message: "The model is busy; retrying (2 of 4)…"}})
		return scriptedRun(0)(ctx, q, emit)
	})
	ts := newTestServer(t, Config{Asker: asker})
	_, evs := ask(t, ts, "q")
	if types(evs) != "status,context,tool,sql,result,present,done" {
		t.Fatalf("events %s", types(evs))
	}
	if sd := dataOf[StatusData](t, evs, EventStatus); sd != (StatusData{Kind: StatusRetrying, Message: "The model is busy; retrying (2 of 4)…"}) {
		t.Errorf("status = %+v", sd)
	}
}
