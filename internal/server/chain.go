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
// busy, rate-limited or slow.
const DefaultProviderCooldown = 2 * time.Minute

// Cooldowns of providers that refused a request for a reason that lasts (see
// providerReason).
const (
	// LongCooldown: the quota is used up, the key was refused, or the model
	// does not exist.
	LongCooldown = time.Hour
	// RequestCooldown: the request was too large for the provider's tier, or
	// refused as it is.
	RequestCooldown = 10 * time.Minute
)

// DefaultMaxAttempts is the most providers a Chain tries for one question.
const DefaultMaxAttempts = 6

// Reason codes of provider errors, as llm.BusyError and llm.UnavailableError
// report them through ProviderReason (the server does not import llm).
const (
	reasonQuota       = "quota"
	reasonAuth        = "auth"
	reasonNotFound    = "not_found"
	reasonTooLarge    = "too_large"
	reasonBadRequest  = "bad_request"
	reasonTimeout     = "timeout"
	reasonRateLimited = "rate_limited"
	reasonBusy        = "busy"
)

// providerReasoner is a provider error (in an Asker error's cause chain) that
// knows why the provider could not answer.
type providerReasoner interface {
	ProviderReason() string
}

// providerReason returns the reason code of the provider error in err's
// chain, or "".
func providerReason(err error) string {
	var r providerReasoner
	if errors.As(err, &r) {
		return r.ProviderReason()
	}
	return ""
}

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
	// Cooldown is how long a busy, rate-limited or slow provider is skipped
	// (0 means DefaultProviderCooldown).
	Cooldown time.Duration
	// MaxAttempts caps the providers tried for one question (0 means
	// DefaultMaxAttempts).
	MaxAttempts int
	// Now is the clock of the cooldowns (nil means time.Now).
	Now func() time.Time
}

// Chain is an Asker that answers each question with the first healthy
// provider and, when that provider fails as busy, rate-limited, timed out or
// with a provider error before any SQL was sent, starts the whole question
// again on the next one, after a switching status event that names the
// reason. It never switches in the middle of a conversation (tool-call
// formats and thought signatures belong to one provider), and never once SQL
// was sent. At most MaxAttempts providers are tried per question.
//
// Time: Timeout is one deadline over the whole chain, and each attempt may
// use all that is left of it. Failing fast is the job of the links: in chain
// mode each model call has its own short time limit and no retries (the next
// provider is the retry), so a rate-limited or refusing provider fails in
// well under a second and one that hangs costs one call's time limit. A
// healthy but slow provider, whose agent needs several calls, can still use
// the whole question's time. (The earlier rule, half of the time left per
// attempt, cut such answers off and still let a hang cost half the budget.)
//
// Circuit breaker: a provider that failed is skipped for a cooldown that
// depends on why: an hour for a used-up quota, a refused key or an unknown
// model (quota and key failures cool every link of the same profile, since
// they belong to the account); ten minutes for a request too large or
// refused; Cooldown when busy, rate-limited or slow. When every provider is
// cooling down, the one whose cooldown ends first is still tried. A success
// clears a provider's cooldown.
//
// The attempts' done events are merged into one, sent at the end: costs and
// tokens are summed over all attempts (all were really spent), turns and tool
// calls are the last attempt's, latency covers the whole chain, and provider
// and model name the link that answered (or was tried last).
type Chain struct {
	links       []ChainLink
	timeout     time.Duration
	cooldown    time.Duration
	maxAttempts int
	now         func() time.Time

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
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = DefaultMaxAttempts
	}
	return &Chain{
		links:       links,
		timeout:     cfg.Timeout,
		cooldown:    cfg.Cooldown,
		maxAttempts: cfg.MaxAttempts,
		now:         cfg.Now,
		until:       make([]time.Time, len(cfg.Links)),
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

// cooldownFor is how long a link that failed with kind and reason is
// skipped (0: not at all), and whether every link of its profile is.
func (c *Chain) cooldownFor(kind ErrorKind, reason string) (time.Duration, bool) {
	switch reason {
	case reasonQuota, reasonAuth:
		return LongCooldown, true
	case reasonNotFound:
		return LongCooldown, false
	case reasonTooLarge, reasonBadRequest:
		return RequestCooldown, false
	case reasonTimeout, reasonRateLimited, reasonBusy:
		return c.cooldown, false
	}
	if kind == KindBusy || kind == KindLimit {
		return c.cooldown, false
	}
	return 0, false
}

// cool starts link i's cooldown after a failure (and, when shared, that of
// every link of the same profile; a running cooldown is never shortened).
func (c *Chain) cool(i int, kind ErrorKind, reason string) {
	d, shared := c.cooldownFor(kind, reason)
	if d <= 0 {
		return
	}
	until := c.now().Add(d)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.until[i] = until
	if !shared {
		return
	}
	for j, l := range c.links {
		if l.Name == c.links[i].Name && c.until[j].Before(until) {
			c.until[j] = until
		}
	}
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

		err := link.Asker.Ask(qctx, question, tap)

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
		reason := providerReason(err)
		c.cool(i, kind, reason)
		if !failover || sent {
			allFailover = false
		}
		if !failover || sent || ctx.Err() != nil || qctx.Err() != nil || attempts >= c.maxAttempts {
			break
		}
		ni, nok := c.next(tried)
		if !nok {
			break
		}
		nl := c.links[ni]
		emit(Event{Type: EventStatus, Data: StatusData{
			Kind:    StatusSwitching,
			Message: fmt.Sprintf("%s: %s; trying %s (%s)…", link.Label, failReason(kind, reason), nl.Label, shortModel(nl.Model)),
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

// failoverKind returns err's kind and whether another provider may take the
// question: busy, rate limits, provider errors, and an attempt that timed
// out while the question still has time.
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

// failReason says briefly what went wrong, after the provider's label. It is
// built from the error's kind and reason code only, never from the provider's
// reply.
func failReason(kind ErrorKind, reason string) string {
	switch reason {
	case reasonQuota:
		return "daily quota used"
	case reasonAuth:
		return "API key refused"
	case reasonNotFound:
		return "model not available"
	case reasonTooLarge:
		return "request too large"
	case reasonBadRequest:
		return "request refused"
	case reasonTimeout:
		return "no answer in time"
	case reasonRateLimited:
		return "rate-limited"
	case reasonBusy:
		return "busy"
	}
	switch kind {
	case KindBusy:
		return "busy"
	case KindLimit:
		return "rate-limited"
	case KindTimeout:
		return "no answer in time"
	}
	return "failed"
}

// shortModel is a model id without its vendor path and variant tag:
// "google/gemma-4-31b-it:free" becomes "gemma-4-31b-it".
func shortModel(model string) string {
	if i := strings.LastIndexByte(model, '/'); i >= 0 && i < len(model)-1 {
		model = model[i+1:]
	}
	if i := strings.IndexByte(model, ':'); i > 0 {
		model = model[:i]
	}
	return model
}
