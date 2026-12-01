package llm

import (
	"sync"
	"sync/atomic"
	"time"
)

// Process-wide pacing for OpenAI-compatible chat calls, so a long eval stays
// under a provider's hourly request limit instead of bursting into 429s.
// Embedding calls to local Ollama are not paced.
var (
	paceMu       sync.Mutex
	paceInterval time.Duration
	paceNext     time.Time
	requestCount atomic.Int64
)

// SetMaxRequestsPerHour spaces chat requests evenly so at most n are sent per
// hour. n <= 0 turns pacing off.
func SetMaxRequestsPerHour(n int) {
	paceMu.Lock()
	defer paceMu.Unlock()
	if n <= 0 {
		paceInterval = 0
		return
	}
	paceInterval = time.Hour / time.Duration(n)
}

// RequestCount returns how many chat requests have been sent so far.
func RequestCount() int64 { return requestCount.Load() }

var promptTokens, completionTokens atomic.Int64

func addTokenUsage(prompt, completion int64) {
	promptTokens.Add(prompt)
	completionTokens.Add(completion)
}

// TokenUsage returns the prompt and completion tokens reported by the API so
// far (0 when the provider does not report usage).
func TokenUsage() (prompt, completion int64) {
	return promptTokens.Load(), completionTokens.Load()
}

func waitForTurn() {
	paceMu.Lock()
	interval := paceInterval
	now := time.Now()
	wait := time.Duration(0)
	if interval > 0 {
		if paceNext.After(now) {
			wait = paceNext.Sub(now)
			paceNext = paceNext.Add(interval)
		} else {
			paceNext = now.Add(interval)
		}
	}
	paceMu.Unlock()

	if wait > 0 {
		time.Sleep(wait)
	}
	requestCount.Add(1)
}
