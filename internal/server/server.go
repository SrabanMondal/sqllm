// Package server serves the ask pipeline over HTTP: GET /api/info, POST
// /api/ask streamed as server-sent events, and the embedded web page. It
// knows nothing of the pipeline: an injected Asker runs a question and an
// InfoProvider describes the database. Guards: a daily spend cap kept in a
// ledger, a per-IP hourly limit, a concurrency limit, a question length cap
// and a request body cap.
package server

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Asker runs one question and reports its steps through emit. It should emit
// a done event (with the run's real cost) at the end of any run that called
// a model. Errors that should reach the client as something other than a
// generic provider error are *AskError. Asker must stop when ctx ends.
type Asker interface {
	Ask(ctx context.Context, question string, emit func(Event)) error
}

// Info describes the served database.
type Info struct {
	Database string
	Tables   int
	Model    string
	Privacy  string
	// Replay is true when answers are recorded ones played back, not live.
	Replay bool
	// Providers are the model providers questions may be sent to, in the
	// order they are tried (Model is the first one's model).
	Providers []ProviderInfo
}

// ProviderInfo is one model provider that answers questions.
type ProviderInfo struct {
	// Name is the profile name (done.provider refers to it).
	Name  string `json:"name"`
	Model string `json:"model"`
	// Label is a short name for people, such as "Groq".
	Label string `json:"label"`
	// Free is true when the model's price is known to be zero.
	Free bool `json:"free,omitempty"`
}

// InfoProvider supplies Info for GET /api/info.
type InfoProvider interface {
	Info() Info
}

// Defaults for Config's zero fields.
const (
	DefaultDailyBudgetUSD   = 0.30
	DefaultPerIPPerHour     = 10
	DefaultMaxConcurrent    = 2
	DefaultMaxQuestionChars = 300
	DefaultMaxBodyBytes     = 8 << 10
)

// Config holds the server's dependencies and guards.
type Config struct {
	Asker Asker
	Info  InfoProvider
	// Ledger is the daily spend cap. Nil means no spend is tracked: only for
	// askers that never call a model, such as a Replay.
	Ledger *Ledger
	// ReserveUSD is held from the daily budget for each running question:
	// the most one question may cost (the agent's cost budget).
	ReserveUSD       float64
	PerIPPerHour     int // 0 means DefaultPerIPPerHour; negative disables
	MaxConcurrent    int
	MaxQuestionChars int
	MaxBodyBytes     int64
	TrustProxy       bool
	Examples         []string
	Log              *slog.Logger
	Now              func() time.Time
}

// Server is the HTTP layer. Build it with New and serve Handler().
type Server struct {
	cfg  Config
	rate *RateLimiter
	gate *Gate
	log  *slog.Logger
	mux  *http.ServeMux
}

//go:embed web
var webFS embed.FS

// New checks cfg, fills defaults and builds the routes.
func New(cfg Config) (*Server, error) {
	if cfg.Asker == nil || cfg.Info == nil {
		return nil, errors.New("server: Asker and Info are required")
	}
	if cfg.PerIPPerHour == 0 {
		cfg.PerIPPerHour = DefaultPerIPPerHour
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = DefaultMaxConcurrent
	}
	if cfg.MaxQuestionChars <= 0 {
		cfg.MaxQuestionChars = DefaultMaxQuestionChars
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Examples == nil {
		cfg.Examples = []string{}
	}
	s := &Server{
		cfg:  cfg,
		rate: NewRateLimiter(cfg.PerIPPerHour, time.Hour, cfg.Now),
		gate: NewGate(cfg.MaxConcurrent),
		log:  cfg.Log,
		mux:  http.NewServeMux(),
	}
	web, err := fs.Sub(webFS, "web")
	if err != nil {
		return nil, err
	}
	s.mux.HandleFunc("GET /api/info", s.handleInfo)
	s.mux.HandleFunc("POST /api/ask", s.handleAsk)
	s.mux.Handle("GET /", staticHandler(web))
	return s, nil
}

// Handler returns the server's routes.
func (s *Server) Handler() http.Handler { return s.mux }

// pageCSP allows the page's own files only: no inline script or style, no
// other origin.
const pageCSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// staticTypes fixes the content types of the page's files: the OS mime
// table (the Windows registry in particular) may map .js to text/plain.
var staticTypes = map[string]string{
	".html": "text/html; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".svg":  "image/svg+xml",
	".json": "application/json",
}

// staticHandler serves the embedded page with fixed content types and a
// strict content security policy.
func staticHandler(files fs.FS) http.Handler {
	fileServer := http.FileServerFS(files)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasSuffix(p, "/") {
			p += "index.html"
		}
		if ct, ok := staticTypes[strings.ToLower(path.Ext(p))]; ok {
			w.Header().Set("Content-Type", ct)
		}
		h := w.Header()
		h.Set("Content-Security-Policy", pageCSP)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-cache")
		fileServer.ServeHTTP(w, r)
	})
}

// InfoResponse is GET /api/info's body (and the info block of a replay
// file).
type InfoResponse struct {
	Database string     `json:"database"`
	Tables   int        `json:"tables"`
	Model    string     `json:"model"`
	Privacy  string     `json:"privacy"`
	Replay   bool       `json:"replay,omitempty"`
	Examples []string   `json:"examples"`
	Budget   BudgetInfo `json:"budget"`
	// Providers lists the model providers in the order they are tried.
	Providers []ProviderInfo `json:"providers,omitempty"`
}

// BudgetInfo is today's spend against the daily cap (both 0 with no ledger).
type BudgetInfo struct {
	SpentTodayUSD float64 `json:"spent_today_usd"`
	DailyCapUSD   float64 `json:"daily_cap_usd"`
}

func (s *Server) handleInfo(w http.ResponseWriter, _ *http.Request) {
	in := s.cfg.Info.Info()
	var spent, capUSD float64
	if s.cfg.Ledger != nil {
		spent, capUSD = s.cfg.Ledger.Status()
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(InfoResponse{
		Database: in.Database, Tables: in.Tables, Model: in.Model, Privacy: in.Privacy,
		Replay:    in.Replay,
		Examples:  s.cfg.Examples,
		Budget:    BudgetInfo{SpentTodayUSD: spent, DailyCapUSD: capUSD},
		Providers: in.Providers,
	})
}

type askRequest struct {
	Question string `json:"question"`
}

// handleAsk runs the guards, then streams the question's events. A refused
// request gets a 4xx/5xx status and one error event. Once a run started, the
// status is 200 and the stream ends with done (an error event, when there is
// one, comes just before it).
func (s *Server) handleAsk(w http.ResponseWriter, r *http.Request) {
	started := s.cfg.Now()
	refuse := func(status int, kind ErrorKind, msg string) {
		s.log.Info("question", "status", string(kind), "http", status)
		sse := newSSE(w)
		sse.start(status)
		sse.send(Event{Type: EventError, Data: ErrorData{Kind: kind, Message: msg}})
	}

	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)
	var req askRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			refuse(http.StatusRequestEntityTooLarge, KindBadRequest, "The request is too large.")
			return
		}
		refuse(http.StatusBadRequest, KindBadRequest, `Send JSON like {"question": "..."}.`)
		return
	}
	// The body is read: lift the server's read deadline, or it would cancel
	// the request's context in the middle of a long answer.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})

	q := strings.TrimSpace(req.Question)
	n := utf8.RuneCountInString(q)
	switch {
	case n == 0:
		refuse(http.StatusBadRequest, KindBadRequest, "The question is empty.")
		return
	case n > s.cfg.MaxQuestionChars:
		refuse(http.StatusBadRequest, KindBadRequest, "The question is too long (at most "+strconv.Itoa(s.cfg.MaxQuestionChars)+" characters).")
		return
	}

	// A budget or limit refusal is answered from a recording instead, when
	// the Asker has one (OfflineAnswerer): no model runs and nothing is
	// charged.
	refuseOrRecorded := func(status int, kind ErrorKind, msg string) {
		if oa, ok := s.cfg.Asker.(OfflineAnswerer); ok && oa.HasRecorded(q) {
			refusal := ErrorData{Kind: kind, Message: msg}
			_, st := s.run(w, r, q, nil, func(ctx context.Context, q string, emit func(Event)) error {
				return oa.AnswerRecorded(ctx, q, refusal, emit)
			})
			s.log.Info("question", "chars", n, "cost_usd", 0, "status", "recorded:"+st, "refused", string(kind),
				"ms", s.cfg.Now().Sub(started).Milliseconds())
			return
		}
		refuse(status, kind, msg)
	}

	ok, undoRate := s.rate.Allow(clientIP(r, s.cfg.TrustProxy))
	if !ok {
		refuseOrRecorded(http.StatusTooManyRequests, KindLimit, "Too many questions from your address this hour. Please try later.")
		return
	}
	if !s.gate.TryAcquire() {
		undoRate()
		refuseOrRecorded(http.StatusServiceUnavailable, KindLimit, "The demo is busy answering other questions. Please try again in a minute.")
		return
	}
	defer s.gate.Release()
	var res *Reservation
	if s.cfg.Ledger != nil {
		var err error
		if res, err = s.cfg.Ledger.Reserve(s.cfg.ReserveUSD); err != nil {
			undoRate()
			refuseOrRecorded(http.StatusTooManyRequests, KindBudget, "Today's budget for this demo is used up. Please come back tomorrow (UTC).")
			return
		}
	}

	cost, status := s.run(w, r, q, res, s.cfg.Asker.Ask)
	s.log.Info("question", "chars", n, "cost_usd", cost, "status", status, "ms", s.cfg.Now().Sub(started).Milliseconds())
}

// run streams one admitted question through ask and commits its cost (res
// is nil with no ledger, or when nothing may be charged). It returns the cost
// recorded and a status word for the log.
func (s *Server) run(w http.ResponseWriter, r *http.Request, q string, res *Reservation, ask func(context.Context, string, func(Event)) error) (float64, string) {
	sse := newSSE(w)
	sse.start(http.StatusOK)
	defer sse.close()

	var mu sync.Mutex
	var done *DoneData
	emit := func(e Event) {
		switch e.Type {
		case EventDone:
			// Held back so that an error event can come first.
			if d, ok := e.Data.(DoneData); ok {
				mu.Lock()
				done = &d
				mu.Unlock()
			}
			return
		case EventError, EventPresent:
			return // the server sends these itself
		}
		sse.send(e)
		if e.Type == EventResult {
			if rd, ok := e.Data.(ResultData); ok {
				sse.send(Event{Type: EventPresent, Data: ChoosePresentation(rd.Columns, rd.Rows)})
			}
		}
	}

	err := s.askSafely(r.Context(), q, emit, ask)
	mu.Lock()
	defer mu.Unlock()

	// The real cost; with no done event, assume the whole reservation was
	// spent rather than undercount.
	cost := s.cfg.ReserveUSD
	if done != nil {
		cost = done.CostUSD
	}
	if res != nil {
		if cerr := res.Commit(cost); cerr != nil {
			s.log.Error("ledger write failed", "error", cerr)
		}
	}

	status := "ok"
	if err != nil {
		pe := publicError(err)
		status = string(pe.Kind)
		if r.Context().Err() != nil {
			status = "canceled"
		} else {
			s.log.Warn("question failed", "kind", pe.Kind, "error", err)
		}
		sse.send(Event{Type: EventError, Data: pe})
	}
	if done != nil {
		sse.send(Event{Type: EventDone, Data: *done})
	}
	return cost, status
}

// askSafely calls ask and turns a panic into an error.
func (s *Server) askSafely(ctx context.Context, q string, emit func(Event), ask func(context.Context, string, func(Event)) error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			s.log.Error("asker panic", "panic", p)
			err = errors.New("internal error")
		}
	}()
	return ask(ctx, q, emit)
}
