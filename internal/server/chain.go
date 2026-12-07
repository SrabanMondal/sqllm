package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// DefaultProviderCooldown is how long a Chain skips a provider after it was
// busy or rate-limited.
const DefaultProviderCooldown = 2 * time.Minute

// allFailedMessage is the error of a question that every provider of a Chain
// failed.
const allFailedMessage = "None of the model providers can answer right now (they are busy or failing). Try again in a minute, or pick a recorded example."

// ChainLink is one model provider of a Chain.
type ChainLink struct {
	// Name is the profile name and Model its model id; Label is a short name
	// for people ("Groq") used in switching notes.
	Name, Model, Label string
	Asker              Asker
}

// ChainConfig configures NewChain.
type ChainConfig struct {
	// Links are tried in order.
	Links []ChainLink
	// Timeout covers the whole question, over every attempt (0: none).
	Timeout time.Duration
	// Cooldown is how long a busy or rate-limited provider is skipped (0
	// means DefaultProviderCooldown).
	Cooldown time.Duration
	// Now is the clock of the cooldowns (nil means time.Now).
	Now func() time.Time
}

// Chain is an Asker that answers each question with the first healthy
// provider and, when that provider fails as busy, rate-limited, timed out or
// with a provider error before any SQL was sent, starts the whole question
// again on the next one, after a switching status event. It never switches
// in the middle of a conversation (tool-call formats and thought signatures
// belong to one provider), and never once SQL was sent.
//
// Time: Timeout is one deadline over the whole chain. An attempt that another
// provider could follow gets half of the time left; the last possible attempt
// gets all of it. Busy and rate-limited providers usually fail within seconds
// (a 503 or 429 and a few short retries), which leaves most of the time to the
// next one; a provider that hangs costs at most half of what is left.
//
// Circuit breaker: a provider that failed busy or rate-limited is skipped for
// Cooldown. When every provider is cooling down, the one whose cooldown ends
// first is still tried. A success clears a provider's cooldown.
//
// The attempts' done events are merged into one, sent at the end: costs and
// tokens are summed over all attempts (all were really spent), turns and tool
// calls are the last attempt's, latency covers the whole chain, and provider
// and model name the link that answered (or was tried last).
type Chain struct {
	links    []ChainLink
	timeout  time.Duration
	cooldown time.Duration
	now      func() time.Time

	mu    sync.Mutex
	until []time.Time // per link: skipped while now is before this
}

// NewChain checks cfg and builds a Chain.
func NewChain(cfg ChainConfig) (*Chain, error) {
	if len(cfg.Links) == 0 {
		return nil, errors.New("chain: at least one provider is required")
	}
	for i, l := range cfg.Links {
		if l.Asker == nil || strings.TrimSpace(l.Name) == "" {
			return nil, fmt.Errorf("chain: provider %d needs a name and an Asker", i+1)
		}
	}
	links := append([]ChainLink(nil), cfg.Links...)
	for i := range links {
		if strings.TrimSpace(links[i].Label) == "" {
			links[i].Label = links[i].Name
		}
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = DefaultProviderCooldown
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Chain{
		links:    links,
		timeout:  cfg.Timeout,
		cooldown: cfg.Cooldown,
		now:      cfg.Now,
		until:    make([]time.Time, len(cfg.Links)),
	}, nil
}

// next picks the link to try after those in tried: the first healthy one in
// order, or, when nothing was tried yet and every link is cooling down, the
// one whose cooldown ends first.
func (c *Chain) next(tried []bool) (int, bool) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	soonest, anyTried := -1, false
	for i := range c.links {
		if tried[i] {
			anyTried = true
			continue
		}
		if !now.Before(c.until[i]) {
			return i, true
		}
		if soonest < 0 || c.until[i].Before(c.until[soonest]) {
			soonest = i
		}
	}
	if anyTried || soonest < 0 {
		return 0, false
	}
	return soonest, true
}

// cool starts link i's cooldown; heal ends it.
func (c *Chain) cool(i int) {
	c.mu.Lock()
	c.until[i] = c.now().Add(c.cooldown)
	c.mu.Unlock()
}

func (c *Chain) heal(i int) {
	c.mu.Lock()
	c.until[i] = time.Time{}
	c.mu.Unlock()
}

// Ask runs question on the chain as described on Chain.
func (c *Chain) Ask(ctx context.Context, question string, emit func(Event)) error {
	start := time.Now()
	qctx, cancel := ctx, context.CancelFunc(func() {})
	if c.timeout > 0 {
		qctx, cancel = context.WithTimeout(ctx, c.timeout)
	}
	defer cancel()

	tried := make([]bool, len(c.links))
	var total DoneData
	sawDone := false
	attempts := 0
	allFailover := true
	var runErr error

	i, ok := c.next(tried)
	for ok {
		tried[i] = true
		attempts++
		link := c.links[i]

		var mu sync.Mutex
		sqlSent := false
		var done *DoneData
		tap := func(e Event) {
			mu.Lock()
			switch e.Type {
			case EventSQL:
				sqlSent = true
			case EventDone:
				if d, ok := e.Data.(DoneData); ok {
					done = &d
					mu.Unlock()
					return
				}
			}
			mu.Unlock()
			emit(e)
		}

		_, more := c.next(tried)
		actx, acancel := attemptContext(qctx, more)
		err := link.Asker.Ask(actx, question, tap)
		acancel()

		mu.Lock()
		d, sent := done, sqlSent
		mu.Unlock()
		if d != nil {
			sawDone = true
			total.CostUSD += d.CostUSD
			total.InputTokens += d.InputTokens
			total.OutputTokens += d.OutputTokens
			total.Turns, total.ToolCalls = d.Turns, d.ToolCalls
		}
		total.Provider, total.Model = link.Name, link.Model
		if d != nil && d.Model != "" {
			total.Model = d.Model
		}

		runErr = err
		if err == nil {
			c.heal(i)
			break
		}
		kind, failover := failoverKind(err, qctx)
		if kind == KindBusy || kind == KindLimit {
			c.cool(i)
		}
		if !failover || sent {
			allFailover = false
		}
		if !failover || sent || ctx.Err() != nil || qctx.Err() != nil {
			break
		}
		ni, nok := c.next(tried)
		if !nok {
			break
		}
		nl := c.links[ni]
		emit(Event{Type: EventStatus, Data: StatusData{
			Kind:    StatusSwitching,
			Message: fmt.Sprintf("%s %s; trying %s (%s)…", link.Label, failReason(kind), nl.Label, nl.Model),
		}})
		i, ok = ni, true
	}

	if sawDone {
		total.LatencyMs = time.Since(start).Milliseconds()
		emit(Event{Type: EventDone, Data: total})
	}
	if runErr != nil && attempts > 1 && allFailover && ctx.Err() == nil {
		return NewError(KindBusy, allFailedMessage, runErr)
	}
	return runErr
}

// attemptContext bounds one attempt: half of the time left when another
// provider could follow, else all of it.
func attemptContext(qctx context.Context, more bool) (context.Context, context.CancelFunc) {
	deadline, ok := qctx.Deadline()
	if !ok || !more {
		return context.WithCancel(qctx)
	}
	left := time.Until(deadline)
	if left <= 0 {
		return context.WithCancel(qctx)
	}
	return context.WithTimeout(qctx, left/2)
}

// failoverKind returns err's kind and whether another provider may take the
// question: busy, rate limits, provider errors, and an attempt that ran out
// of its share of time while the question still has time.
func failoverKind(err error, qctx context.Context) (ErrorKind, bool) {
	var ae *AskError
	if errors.As(err, &ae) {
		switch ae.Kind {
		case KindBusy, KindLimit, KindProvider:
			return ae.Kind, true
		case KindTimeout:
			return ae.Kind, qctx.Err() == nil
		}
		return ae.Kind, false
	}
	if errors.Is(err, context.Canceled) {
		return KindProvider, false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return KindTimeout, qctx.Err() == nil
	}
	return KindProvider, true // a raw error is shown as a provider error
}

// failReason says what went wrong, after the provider's label.
func failReason(kind ErrorKind) string {
	switch kind {
	case KindBusy:
		return "is busy"
	case KindLimit:
		return "is rate-limited"
	case KindTimeout:
		return "did not answer in time"
	}
	return "failed"
}
