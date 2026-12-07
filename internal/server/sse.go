package server

import (
	"encoding/json"
	"net/http"
	"sync"
)

// sseWriter writes server-sent events: "event: <type>\ndata: <json>\n\n",
// flushed one by one. Safe for concurrent use.
type sseWriter struct {
	mu sync.Mutex
	w  http.ResponseWriter
	f  http.Flusher
	// closed is set when the handler is done: later sends are dropped.
	closed bool
}

func (s *sseWriter) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

func newSSE(w http.ResponseWriter) *sseWriter {
	f, _ := w.(http.Flusher)
	return &sseWriter{w: w, f: f}
}

func (s *sseWriter) start(status int) {
	h := s.w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no") // ask nginx-style proxies not to buffer
	s.w.WriteHeader(status)
	if s.f != nil {
		s.f.Flush()
	}
}

// send writes one event; write errors (a gone client) are ignored: the
// request context tells the run to stop.
func (s *sseWriter) send(e Event) {
	data, err := json.Marshal(e.Data)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	_, _ = s.w.Write([]byte("event: " + e.Type + "\ndata: "))
	_, _ = s.w.Write(data)
	_, _ = s.w.Write([]byte("\n\n"))
	if s.f != nil {
		s.f.Flush()
	}
}
