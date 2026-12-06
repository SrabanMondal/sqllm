package llm

import "sync"

// Usage is the token count of one request (or a sum of many). InputTokens
// excludes cached tokens: the request's total input is
// InputTokens + CacheReadTokens + CacheWriteTokens.
type Usage struct {
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
}

// TotalInput is all input tokens of the request, cached or not.
func (u Usage) TotalInput() int64 {
	return u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
}

// Add returns the field-wise sum of u and v.
func (u Usage) Add(v Usage) Usage {
	return Usage{
		InputTokens:      u.InputTokens + v.InputTokens,
		OutputTokens:     u.OutputTokens + v.OutputTokens,
		CacheReadTokens:  u.CacheReadTokens + v.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens + v.CacheWriteTokens,
	}
}

// Meter counts chat requests, token usage and estimated cost. It is safe for
// concurrent use. Give each run (or test) its own Meter through Config.Meter
// to keep their numbers apart; clients without one use DefaultMeter.
type Meter struct {
	mu       sync.Mutex
	requests int64
	usage    Usage
	costUSD  float64
}

// NewMeter returns an empty meter.
func NewMeter() *Meter { return &Meter{} }

// CountRequest records one chat request sent.
func (m *Meter) CountRequest() {
	m.mu.Lock()
	m.requests++
	m.mu.Unlock()
}

// Record adds one request's usage and its estimated cost (priced by
// EstimateUsageCost) and returns that cost.
func (m *Meter) Record(model string, u Usage, batch bool) float64 {
	c := EstimateUsageCost(model, u, batch)
	m.mu.Lock()
	m.usage = m.usage.Add(u)
	m.costUSD += c
	m.mu.Unlock()
	return c
}

// AddUsage adds tokens without pricing them (endpoints whose price is unknown).
func (m *Meter) AddUsage(u Usage) {
	m.mu.Lock()
	m.usage = m.usage.Add(u)
	m.mu.Unlock()
}

// Requests returns how many chat requests were counted.
func (m *Meter) Requests() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requests
}

// Usage returns the summed token usage.
func (m *Meter) Usage() Usage {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.usage
}

// CostUSD returns the summed estimated cost.
func (m *Meter) CostUSD() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.costUSD
}

// DefaultMeter is used by clients whose Config.Meter is nil.
var DefaultMeter = NewMeter()

func meterOrDefault(m *Meter) *Meter {
	if m == nil {
		return DefaultMeter
	}
	return m
}

// RequestCount returns how many chat requests DefaultMeter has counted.
func RequestCount() int64 { return DefaultMeter.Requests() }

// TokenUsage returns DefaultMeter's prompt tokens (cached ones included) and
// completion tokens (0 when the provider does not report usage).
func TokenUsage() (prompt, completion int64) {
	u := DefaultMeter.Usage()
	return u.TotalInput(), u.OutputTokens
}

// CostUSD returns DefaultMeter's estimated spend of this process so far.
func CostUSD() float64 { return DefaultMeter.CostUSD() }
