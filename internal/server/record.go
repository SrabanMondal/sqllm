package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Recorder is an Asker that wraps another one and writes each answered
// question, with its events and their real delays, to a replay file (see
// ReplayFile). A question asked again replaces its earlier recording. Runs
// that fail or are canceled are not recorded, nor runs answered from a
// recording (a fallback status); status events are passed on, not recorded.
// When a Chain switches provider, the failed attempt's steps are dropped, and
// the answer notes the provider and model from its done event. The file is
// rewritten atomically after each answer, with info taken fresh from Info.
type Recorder struct {
	inner Asker
	info  InfoProvider
	path  string
	log   *slog.Logger
	now   func() time.Time

	mu   sync.Mutex
	file ReplayFile
}

// NewRecorder wraps inner. An existing replay file at path is kept and added
// to; a missing one is created on the first answer. log may be nil.
func NewRecorder(inner Asker, info InfoProvider, path string, log *slog.Logger) (*Recorder, error) {
	if inner == nil || info == nil || strings.TrimSpace(path) == "" {
		return nil, errors.New("recorder: an Asker, an InfoProvider and a path are required")
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	r := &Recorder{inner: inner, info: info, path: path, log: log, now: time.Now}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("read record file: %w", err)
	default:
		if err := json.Unmarshal(data, &r.file); err != nil {
			return nil, fmt.Errorf("record file %s is not a replay file: %w", path, err)
		}
	}
	return r, nil
}

// Ask runs the question on the wrapped Asker, passing every event through,
// and records the run when it ends without an error.
func (r *Recorder) Ask(ctx context.Context, question string, emit func(Event)) error {
	var mu sync.Mutex
	var events []ReplayEvent
	var provider, model string
	fallback := false
	last := r.now()
	tap := func(e Event) {
		emit(e)
		if e.Type == EventStatus {
			// Retry notes are not part of the answer; a fallback means
			// the answer is itself a recording; a switch to another
			// provider drops the failed attempt's steps.
			if sd, ok := e.Data.(StatusData); ok {
				mu.Lock()
				switch sd.Kind {
				case StatusFallback:
					fallback = true
				case StatusSwitching:
					events = nil
				}
				mu.Unlock()
			}
			return
		}
		data, err := json.Marshal(e.Data)
		if err != nil {
			return
		}
		mu.Lock()
		if d, ok := e.Data.(DoneData); ok {
			provider, model = d.Provider, d.Model
		}
		now := r.now()
		events = append(events, ReplayEvent{Type: e.Type, Data: data, DelayMs: now.Sub(last).Milliseconds()})
		last = now
		mu.Unlock()
	}
	err := r.inner.Ask(ctx, question, tap)
	if err != nil || ctx.Err() != nil {
		return err
	}
	mu.Lock()
	answer := ReplayAnswer{Question: strings.TrimSpace(question), Provider: provider, Model: model, Events: events}
	skip := fallback
	mu.Unlock()
	if skip {
		return nil
	}
	if werr := r.add(answer); werr != nil {
		r.log.Error("record write failed", "error", werr)
	}
	return nil
}

// add puts the answer in the file (replacing one for the same question) and
// writes the file.
func (r *Recorder) add(a ReplayAnswer) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := questionKey(a.Question)
	kept := r.file.Answers[:0:0]
	for _, old := range r.file.Answers {
		if questionKey(old.Question) != key {
			kept = append(kept, old)
		}
	}
	r.file.Answers = append(kept, a)

	in := r.info.Info()
	examples := make([]string, 0, len(r.file.Answers))
	for _, ans := range r.file.Answers {
		examples = append(examples, ans.Question)
	}
	r.file.Info = InfoResponse{
		Database: in.Database, Tables: in.Tables, Model: in.Model, Privacy: in.Privacy,
		Examples: examples, Providers: in.Providers,
	}
	data, err := json.MarshalIndent(r.file, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(r.path, append(data, '\n'))
}

// writeFileAtomic writes data to a temporary file next to path and renames
// it over path, so a reader never sees half a file.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}
