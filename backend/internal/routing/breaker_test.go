package routing

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock { return &fakeClock{t: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func call(b *Breaker, failure bool) bool {
	if !b.Allow() {
		return false
	}
	b.Record(failure)
	return true
}

func TestBreakerTripsOnConsecutiveFailures(t *testing.T) {
	t.Parallel()
	b := NewBreaker(DefaultBreakerConfig(), newClock().Now)
	for range 4 {
		call(b, true)
	}
	if b.Snapshot().State != Closed {
		t.Fatal("tripped before 5 consecutive failures")
	}
	call(b, true)
	if b.Snapshot().State != Open || b.Allow() {
		t.Fatal("should be open and refuse traffic after 5 consecutive failures")
	}
}

func TestBreakerTripsOnFailureRatio(t *testing.T) {
	t.Parallel()
	b := NewBreaker(DefaultBreakerConfig(), newClock().Now)
	// Alternate success/failure: never 5 in a row, but 50% of the window.
	for i := range 6 {
		call(b, i%2 == 0)
	}
	if b.Snapshot().State != Open {
		t.Fatalf("50%% failures over 6 calls should trip, got %+v", b.Snapshot())
	}
}

func TestBreakerIgnoresLowSampleNoise(t *testing.T) {
	t.Parallel()
	b := NewBreaker(DefaultBreakerConfig(), newClock().Now)
	call(b, true)
	call(b, false)
	if b.Snapshot().State != Closed {
		t.Fatal("1 failure in 2 calls (below MinSamples) must not trip")
	}
}

func TestBreakerHalfOpenProbeRecovers(t *testing.T) {
	t.Parallel()
	clk := newClock()
	b := NewBreaker(DefaultBreakerConfig(), clk.Now)
	for range 5 {
		call(b, true)
	}
	clk.Advance(14 * time.Second)
	if b.Allow() {
		t.Fatal("admitted traffic during cooldown")
	}
	clk.Advance(2 * time.Second)
	if !b.Allow() {
		t.Fatal("no probe admitted after cooldown")
	}
	if b.Allow() {
		t.Fatal("a second concurrent probe was admitted in HALF_OPEN")
	}
	b.Record(false) // probe succeeded
	if s := b.Snapshot(); s.State != Closed || s.RecentCalls != 0 {
		t.Fatalf("successful probe should close and reset the breaker, got %+v", s)
	}
}

func TestBreakerFailedProbeReopens(t *testing.T) {
	t.Parallel()
	clk := newClock()
	b := NewBreaker(DefaultBreakerConfig(), clk.Now)
	for range 5 {
		call(b, true)
	}
	clk.Advance(16 * time.Second)
	if !call(b, true) {
		t.Fatal("probe not admitted")
	}
	if b.Snapshot().State != Open || b.Allow() {
		t.Fatal("failed probe should reopen the breaker for another cooldown")
	}
}

func TestBreakerDeclinesAreNotFailures(t *testing.T) {
	t.Parallel()
	b := NewBreaker(DefaultBreakerConfig(), newClock().Now)
	for range 50 {
		call(b, false) // the router records issuer declines as successes
	}
	if b.Snapshot().State != Closed {
		t.Fatal("healthy traffic tripped the breaker")
	}
}

// Many goroutines hammering a half-open breaker: exactly one probe gets in.
func TestBreakerAdmitsOneProbeUnderConcurrency(t *testing.T) {
	t.Parallel()
	clk := newClock()
	b := NewBreaker(DefaultBreakerConfig(), clk.Now)
	for range 5 {
		call(b, true)
	}
	clk.Advance(time.Minute)

	var admitted atomic.Int32
	var wg sync.WaitGroup
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b.Allow() {
				admitted.Add(1)
			}
		}()
	}
	wg.Wait()
	if admitted.Load() != 1 {
		t.Fatalf("%d probes admitted, want exactly 1", admitted.Load())
	}
}
