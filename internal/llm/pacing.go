package llm

import (
	"sync"
	"time"
)

// Pacer spaces chat requests evenly so a long eval stays under a provider's
// hourly request limit instead of bursting into 429s. Embedding calls are not
// paced. The zero value (and a nil *Pacer) does not pace.
type Pacer struct {
	mu       sync.Mutex
	interval time.Duration
	next     time.Time
}

// NewPacer returns a pacer allowing at most perHour requests per hour
// (perHour <= 0 = no pacing).
func NewPacer(perHour int) *Pacer {
	p := &Pacer{}
	p.SetMaxRequestsPerHour(perHour)
	return p
}

// SetMaxRequestsPerHour changes the limit. n <= 0 turns pacing off.
func (p *Pacer) SetMaxRequestsPerHour(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if n <= 0 {
		p.interval = 0
		return
	}
	p.interval = time.Hour / time.Duration(n)
}

// Wait blocks until the caller may send its next request.
func (p *Pacer) Wait() {
	if p == nil {
		return
	}
	p.mu.Lock()
	now := time.Now()
	wait := time.Duration(0)
	if p.interval > 0 {
		if p.next.After(now) {
			wait = p.next.Sub(now)
			p.next = p.next.Add(p.interval)
		} else {
			p.next = now.Add(p.interval)
		}
	}
	p.mu.Unlock()

	if wait > 0 {
		time.Sleep(wait)
	}
}

// DefaultPacer is used by clients whose Config.Pacer is nil.
var DefaultPacer = &Pacer{}

// SetMaxRequestsPerHour sets the limit of DefaultPacer. n <= 0 turns pacing off.
func SetMaxRequestsPerHour(n int) { DefaultPacer.SetMaxRequestsPerHour(n) }

func pacerOrDefault(p *Pacer) *Pacer {
	if p == nil {
		return DefaultPacer
	}
	return p
}
