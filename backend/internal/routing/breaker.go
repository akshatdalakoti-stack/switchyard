package routing

import (
	"sync"
	"time"
)

// BreakerState is a circuit breaker's state.
type BreakerState string

const (
	// Closed: traffic flows normally.
	Closed BreakerState = "CLOSED"
	// Open: the gateway is considered down; no traffic until the cooldown
	// expires.
	Open BreakerState = "OPEN"
	// HalfOpen: the cooldown expired; exactly one probe request at a time is
	// let through to test whether the gateway has recovered.
	HalfOpen BreakerState = "HALF_OPEN"
)

// BreakerConfig tunes when a breaker trips and recovers.
type BreakerConfig struct {
	// Window is how many recent outcomes are remembered.
	Window int
	// MinSamples is the minimum number of outcomes before the failure ratio
	// can trip the breaker (avoids opening on 1 failure out of 1).
	MinSamples int
	// FailureRatio trips the breaker when failures/outcomes in the window
	// reach it.
	FailureRatio float64
	// ConsecutiveFailures trips the breaker regardless of the window.
	ConsecutiveFailures int
	// Cooldown is how long the breaker stays open before probing.
	Cooldown time.Duration
}

// DefaultBreakerConfig: open at >= 50% failures over the last 20 calls
// (minimum 5), or 5 failures in a row; probe after 15s.
func DefaultBreakerConfig() BreakerConfig {
	return BreakerConfig{Window: 20, MinSamples: 5, FailureRatio: 0.5, ConsecutiveFailures: 5, Cooldown: 15 * time.Second}
}

// Breaker is a per-gateway circuit breaker. It counts only *technical*
// failures (errors, timeouts): an issuer decline means the gateway is
// working perfectly. It is safe for concurrent use.
type Breaker struct {
	cfg BreakerConfig
	now func() time.Time

	mu          sync.Mutex
	state       BreakerState
	outcomes    []bool // ring buffer, true = failure
	next        int
	filled      int
	consecutive int
	openedAt    time.Time
	probing     bool // a half-open probe is in flight
}

// NewBreaker returns a closed breaker.
func NewBreaker(cfg BreakerConfig, now func() time.Time) *Breaker {
	if now == nil {
		now = time.Now
	}
	return &Breaker{cfg: cfg, now: now, state: Closed, outcomes: make([]bool, cfg.Window)}
}

// Allow reports whether a request may be sent now. In HALF_OPEN it admits a
// single probe and refuses others until that probe's outcome is recorded.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case Closed:
		return true
	case Open:
		if b.now().Sub(b.openedAt) < b.cfg.Cooldown {
			return false
		}
		b.state = HalfOpen
		fallthrough
	case HalfOpen:
		if b.probing {
			return false
		}
		b.probing = true
		return true
	}
	return false
}

// Release abandons a request admitted by Allow without recording an
// outcome (for example when the caller's deadline expired before it could
// be sent).
func (b *Breaker) Release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.probing = false
}

// ProbeReady reports whether the breaker's cooldown is over and no probe is
// in flight, i.e. the next Allow would admit a recovery probe.
func (b *Breaker) ProbeReady() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case Open:
		return b.now().Sub(b.openedAt) >= b.cfg.Cooldown
	case HalfOpen:
		return !b.probing
	}
	return false
}

// Record stores the outcome of an admitted request. It reports whether
// this outcome was a successful recovery probe (HALF_OPEN -> CLOSED).
func (b *Breaker) Record(failure bool) (recovered bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.state == HalfOpen {
		b.probing = false
		if failure {
			b.trip()
			return false
		}
		b.reset()
		return true
	}

	b.outcomes[b.next] = failure
	b.next = (b.next + 1) % len(b.outcomes)
	if b.filled < len(b.outcomes) {
		b.filled++
	}
	if failure {
		b.consecutive++
	} else {
		b.consecutive = 0
	}
	if b.state == Closed && b.shouldTrip() {
		b.trip()
	}
	return false
}

func (b *Breaker) shouldTrip() bool {
	if b.cfg.ConsecutiveFailures > 0 && b.consecutive >= b.cfg.ConsecutiveFailures {
		return true
	}
	if b.filled < b.cfg.MinSamples {
		return false
	}
	failures := 0
	for i := range b.filled {
		if b.outcomes[i] {
			failures++
		}
	}
	return float64(failures)/float64(b.filled) >= b.cfg.FailureRatio
}

func (b *Breaker) trip() {
	b.state = Open
	b.openedAt = b.now()
	b.probing = false
}

func (b *Breaker) reset() {
	b.state = Closed
	b.consecutive = 0
	b.filled, b.next = 0, 0
	clear(b.outcomes)
}

// BreakerSnapshot is a point-in-time view for monitoring.
type BreakerSnapshot struct {
	State               BreakerState `json:"state"`
	RecentFailures      int          `json:"recent_failures"`
	RecentCalls         int          `json:"recent_calls"`
	ConsecutiveFailures int          `json:"consecutive_failures"`
	OpenedAt            *time.Time   `json:"opened_at,omitempty"`
	RetryAt             *time.Time   `json:"retry_at,omitempty"`
}

// Snapshot returns the breaker's state. An OPEN breaker whose cooldown has
// passed is reported as HALF_OPEN, since the next request would probe.
func (b *Breaker) Snapshot() BreakerSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := BreakerSnapshot{State: b.state, RecentCalls: b.filled, ConsecutiveFailures: b.consecutive}
	for i := range b.filled {
		if b.outcomes[i] {
			s.RecentFailures++
		}
	}
	if b.state != Closed {
		opened, retry := b.openedAt.UTC(), b.openedAt.Add(b.cfg.Cooldown).UTC()
		s.OpenedAt, s.RetryAt = &opened, &retry
		if b.state == Open && !b.now().Before(retry) {
			s.State = HalfOpen
		}
	}
	return s
}
