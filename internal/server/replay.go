package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// A replay file holds recorded answers, so the page can run, be tested and
// be demoed with no database and no model calls. It is one JSON object:
//
//	{
//	  "note": "optional free text",
//	  "info": { ...the body of GET /api/info... },
//	  "answers": [
//	    {
//	      "question": "How many schools are there?",
//	      "events": [
//	        {"type": "context", "data": {...ContextData...}, "delay_ms": 40},
//	        {"type": "tool",    "data": {...ToolData...},    "delay_ms": 900},
//	        {"type": "sql",     "data": {...SQLData...},     "delay_ms": 300},
//	        {"type": "result",  "data": {...ResultData...},  "delay_ms": 20},
//	        {"type": "error",   "data": {...ErrorData...},   "delay_ms": 0},
//	        {"type": "done",    "data": {...DoneData...},    "delay_ms": 5}
//	      ]
//	    }
//	  ]
//	}
//
// Each event's type is an SSE event name and its data has the same JSON shape
// as on the wire. delay_ms is the wait before the event, measured from the
// previous one (or from the start of the run); playback caps it. "present" is
// accepted but skipped: the server derives it from the result again. An
// "error" event ends the run with that error (the server sends it just before
// done). "status" events ({message, kind}) are played back as they are.
// info.examples is ignored: the examples are the recorded questions.

// ReplayFile is a replay file's content. Note is free text for people (for
// example, that a file is hand-made sample data); the server ignores it.
type ReplayFile struct {
	Note    string         `json:"note,omitempty"`
	Info    InfoResponse   `json:"info"`
	Answers []ReplayAnswer `json:"answers"`
}

// ReplayAnswer is one recorded question and its events, in order.
type ReplayAnswer struct {
	Question string `json:"question"`
	// Provider and Model name the profile and model that answered live (set
	// by Recorder from the done event; empty in older files).
	Provider string        `json:"provider,omitempty"`
	Model    string        `json:"model,omitempty"`
	Events   []ReplayEvent `json:"events"`
}

// ReplayEvent is one recorded event.
type ReplayEvent struct {
	Type    string          `json:"type"`
	Data    json.RawMessage `json:"data"`
	DelayMs int64           `json:"delay_ms"`
}

// DefaultReplayMaxDelay caps each recorded wait during playback.
const DefaultReplayMaxDelay = 3 * time.Second

// offlineMessage answers a question that was not recorded.
const offlineMessage = "This is an offline demo with recorded answers only. Pick one of the example questions."

// Replay plays recorded answers back. It is both the Asker and the
// InfoProvider of an offline server.
type Replay struct {
	info    InfoResponse
	answers map[string]ReplayAnswer
	order   []string
	// MaxDelay caps each event's wait (0 means DefaultReplayMaxDelay).
	MaxDelay time.Duration
	// Sleep waits d or until ctx ends (nil means a timer); tests replace it.
	Sleep func(ctx context.Context, d time.Duration) error
}

// LoadReplay reads and checks a replay file.
func LoadReplay(path string) (*Replay, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read replay file: %w", err)
	}
	var f ReplayFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("replay file %s: %w", path, err)
	}
	return NewReplay(f)
}

// NewReplay checks a replay file's content and indexes its answers. A
// question recorded twice keeps its last answer.
func NewReplay(f ReplayFile) (*Replay, error) {
	r := &Replay{info: f.Info, answers: map[string]ReplayAnswer{}}
	for i, a := range f.Answers {
		key := questionKey(a.Question)
		if key == "" {
			return nil, fmt.Errorf("replay answer %d has no question", i+1)
		}
		for j, e := range a.Events {
			if _, err := decodeEventData(e); err != nil {
				return nil, fmt.Errorf("replay answer %d (%q), event %d: %w", i+1, a.Question, j+1, err)
			}
		}
		if _, seen := r.answers[key]; !seen {
			r.order = append(r.order, strings.TrimSpace(a.Question))
		}
		r.answers[key] = a
	}
	return r, nil
}

// Questions returns the recorded questions in file order.
func (r *Replay) Questions() []string {
	return append([]string(nil), r.order...)
}

// Has reports whether question has a recorded answer (same matching as Ask).
func (r *Replay) Has(question string) bool {
	_, ok := r.answers[questionKey(question)]
	return ok
}

// Info describes the recorded database.
func (r *Replay) Info() Info {
	return Info{Database: r.info.Database, Tables: r.info.Tables, Model: r.info.Model, Privacy: r.info.Privacy, Replay: true,
		Providers: r.info.Providers}
}

// Ask plays a recorded answer back, or returns a bad_request error for a
// question that was not recorded.
func (r *Replay) Ask(ctx context.Context, question string, emit func(Event)) error {
	a, ok := r.answers[questionKey(question)]
	if !ok {
		return NewError(KindBadRequest, offlineMessage, nil)
	}
	maxDelay := r.MaxDelay
	if maxDelay <= 0 {
		maxDelay = DefaultReplayMaxDelay
	}
	sleep := r.Sleep
	if sleep == nil {
		sleep = sleepCtx
	}
	var runErr error
	for _, e := range a.Events {
		d := time.Duration(e.DelayMs) * time.Millisecond
		if d > maxDelay {
			d = maxDelay
		}
		if d > 0 {
			if err := sleep(ctx, d); err != nil {
				return err
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		data, _ := decodeEventData(e) // checked by NewReplay
		switch e.Type {
		case EventPresent:
			continue
		case EventError:
			ed := data.(ErrorData)
			runErr = NewError(ed.Kind, ed.Message, nil)
			continue
		}
		emit(Event{Type: e.Type, Data: data})
	}
	return runErr
}

// questionKey is a question's match key: trimmed, inner spaces collapsed,
// lower case.
func questionKey(q string) string {
	return strings.ToLower(strings.Join(strings.Fields(q), " "))
}

// decodeEventData decodes a recorded event's data into its typed form, the
// one the server expects from an Asker.
func decodeEventData(e ReplayEvent) (any, error) {
	var v any
	switch e.Type {
	case EventContext:
		v = &ContextData{}
	case EventTool:
		v = &ToolData{}
	case EventSQL:
		v = &SQLData{}
	case EventResult:
		v = &ResultData{}
	case EventPresent:
		v = &PresentData{}
	case EventDone:
		v = &DoneData{}
	case EventError:
		v = &ErrorData{}
	case EventStatus:
		v = &StatusData{}
	default:
		return nil, fmt.Errorf("unknown event type %q", e.Type)
	}
	if len(e.Data) > 0 {
		if err := json.Unmarshal(e.Data, v); err != nil {
			return nil, fmt.Errorf("%s data: %w", e.Type, err)
		}
	}
	switch d := v.(type) {
	case *ContextData:
		return *d, nil
	case *ToolData:
		return *d, nil
	case *SQLData:
		return *d, nil
	case *ResultData:
		if d.Rows == nil {
			d.Rows = [][]string{}
		}
		if d.Columns == nil {
			d.Columns = []string{}
		}
		return *d, nil
	case *PresentData:
		return *d, nil
	case *DoneData:
		return *d, nil
	case *ErrorData:
		if d.Kind == "" {
			d.Kind = KindProvider
		}
		return *d, nil
	case *StatusData:
		return *d, nil
	}
	return nil, fmt.Errorf("unknown event type %q", e.Type)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
