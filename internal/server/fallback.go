package server

import (
	"context"
	"errors"
	"sync"
)

// OfflineAnswerer is an Asker that can answer some questions from recordings,
// with no model and no cost. When the server refuses a question before it
// runs (the daily budget is used up, or a rate or concurrency limit is hit),
// it asks the Asker for a recorded answer through this interface instead of
// refusing, and charges nothing to the spend ledger.
type OfflineAnswerer interface {
	// HasRecorded reports whether question has a recorded answer.
	HasRecorded(question string) bool
	// AnswerRecorded streams the recorded answer, starting with a fallback
	// status that explains why (refusal is the error the question would
	// have got).
	AnswerRecorded(ctx context.Context, question string, refusal ErrorData, emit func(Event)) error
}

// Fallback is an Asker that runs questions on a live Asker and, when the live
// run fails because the model is busy, the budget is used up or a limit is
// hit, before any SQL was sent, plays a recorded answer of the same question
// instead (matched as Replay matches). It also answers the server's own
// budget and limit refusals (OfflineAnswerer).
//
// A recorded answer is announced with a fallback status event. Its done event
// carries the live run's real cost (zero when nothing ran), never the cost
// recorded in the file, so the spend ledger is only charged for real calls.
// Put Fallback outside a Recorder: a fallback answer then never reaches the
// Recorder (which also skips any run with a fallback status).
type Fallback struct {
	live   Asker
	replay *Replay
}

// NewFallback wraps live with the answers of replay.
func NewFallback(live Asker, replay *Replay) (*Fallback, error) {
	if live == nil || replay == nil {
		return nil, errors.New("fallback: a live Asker and a Replay are required")
	}
	return &Fallback{live: live, replay: replay}, nil
}

// HasRecorded implements OfflineAnswerer.
func (f *Fallback) HasRecorded(question string) bool { return f.replay.Has(question) }

// AnswerRecorded implements OfflineAnswerer.
func (f *Fallback) AnswerRecorded(ctx context.Context, question string, refusal ErrorData, emit func(Event)) error {
	return f.play(ctx, question, refusal.Kind, nil, emit)
}

// Ask runs question live and falls back to its recording as described on
// Fallback.
func (f *Fallback) Ask(ctx context.Context, question string, emit func(Event)) error {
	if !f.replay.Has(question) {
		return f.live.Ask(ctx, question, emit)
	}
	var mu sync.Mutex
	sqlSent := false
	var liveDone *DoneData
	tap := func(e Event) {
		mu.Lock()
		switch e.Type {
		case EventSQL:
			sqlSent = true
		case EventDone:
			// Held: a recorded answer may still follow.
			if d, ok := e.Data.(DoneData); ok {
				liveDone = &d
				mu.Unlock()
				return
			}
		}
		mu.Unlock()
		emit(e)
	}
	err := f.live.Ask(ctx, question, tap)

	mu.Lock()
	done, sent := liveDone, sqlSent
	mu.Unlock()
	kind, ok := fallbackKind(err)
	if !ok || sent || ctx.Err() != nil {
		if done != nil {
			emit(Event{Type: EventDone, Data: *done})
		}
		return err
	}
	return f.play(ctx, question, kind, done, emit)
}

// fallbackKind returns the kind of err when a recording may stand in for it.
func fallbackKind(err error) (ErrorKind, bool) {
	var ae *AskError
	if err == nil || !errors.As(err, &ae) {
		return "", false
	}
	switch ae.Kind {
	case KindBusy, KindBudget, KindLimit:
		return ae.Kind, true
	}
	return "", false
}

// fallbackMessage explains why a recorded answer follows.
func fallbackMessage(kind ErrorKind) string {
	switch kind {
	case KindBudget:
		return "Today's budget for live answers is used up, so this is a recorded answer from an earlier run."
	case KindLimit:
		return "The live model cannot take this question right now, so this is a recorded answer from an earlier run."
	}
	return "The live model is unavailable right now, so this is a recorded answer from an earlier run."
}

// play streams the recorded answer after a fallback status. live is the live
// run's done event (nil when nothing ran): its cost and tokens replace the
// recorded ones.
func (f *Fallback) play(ctx context.Context, question string, kind ErrorKind, live *DoneData, emit func(Event)) error {
	emit(Event{Type: EventStatus, Data: StatusData{Kind: StatusFallback, Message: fallbackMessage(kind)}})
	sawDone := false
	err := f.replay.Ask(ctx, question, func(e Event) {
		if e.Type == EventDone {
			d, _ := e.Data.(DoneData)
			d.CostUSD, d.InputTokens, d.OutputTokens = 0, 0, 0
			if live != nil {
				d.CostUSD, d.InputTokens, d.OutputTokens = live.CostUSD, live.InputTokens, live.OutputTokens
			}
			sawDone = true
			emit(Event{Type: EventDone, Data: d})
			return
		}
		emit(e)
	})
	if !sawDone && live != nil {
		emit(Event{Type: EventDone, Data: *live})
	}
	return err
}
