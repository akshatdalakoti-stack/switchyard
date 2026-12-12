package routing

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/fees"
	"github.com/akshatdalakoti-stack/switchyard/internal/gateway"
	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
)

// fakeGateway behaves according to mode, which tests may change at any time.
type fakeGateway struct {
	name  string
	fee   fees.Schedule
	delay time.Duration

	mu      sync.Mutex
	mode    string // "approve", "decline", "error", "hang"
	charges atomic.Int32
	refunds atomic.Int32
}

func (g *fakeGateway) Name() string        { return g.name }
func (g *fakeGateway) Fees() fees.Schedule { return g.fee }

func (g *fakeGateway) setMode(m string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.mode = m
}

func (g *fakeGateway) Charge(ctx context.Context, req payment.ChargeRequest) (payment.ChargeResult, error) {
	g.charges.Add(1)
	g.mu.Lock()
	mode := g.mode
	g.mu.Unlock()
	res := payment.ChargeResult{Gateway: g.name}
	if g.delay > 0 {
		time.Sleep(g.delay)
	}
	switch mode {
	case "decline":
		res.DeclineCode = "card_declined"
		return res, nil
	case "error":
		return res, gateway.ErrProcessing
	case "hang":
		<-ctx.Done()
		return res, ctx.Err()
	}
	res.Approved, res.Reference, res.Fee = true, g.name+"_ref", g.fee.Fee(req.Amount)
	return res, nil
}

func (g *fakeGateway) Refund(context.Context, payment.RefundRequest) (payment.RefundResult, error) {
	g.refunds.Add(1)
	return payment.RefundResult{Gateway: g.name, Reference: g.name + "_re"}, nil
}

func gw(name string, bps int64, mode string) *fakeGateway {
	return &fakeGateway{name: name, fee: fees.Schedule{BasisPoints: bps}, mode: mode}
}

// newRouter builds a router with no exploration and a fake clock.
func newRouter(t *testing.T, gws ...Gateway) (*Router, *fakeClock) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Exploration = 0
	cfg.AttemptTimeout = 100 * time.Millisecond
	r, err := New(cfg, gws)
	if err != nil {
		t.Fatal(err)
	}
	clk := newClock()
	r.now = clk.Now
	return r, clk
}

func charge(r *Router, amount int64) (payment.ChargeResult, error) {
	return r.Charge(context.Background(), payment.ChargeRequest{PaymentID: uuid.New(), Amount: amount, Currency: "USD", Token: "tok_visa_success"})
}

func TestCheapestHealthyGatewayWins(t *testing.T) {
	t.Parallel()
	r, _ := newRouter(t, gw("gateway_a", 290, "approve"), gw("gateway_b", 150, "approve"), gw("gateway_c", 220, "approve"))

	res, err := charge(r, 100_00)
	if err != nil || res.Gateway != "gateway_b" || len(res.Attempts) != 1 {
		t.Fatalf("got %s (%d attempts, err %v); with equal health the cheapest should win", res.Gateway, len(res.Attempts), err)
	}
	ranked := r.Rank(100_00)
	for _, c := range ranked {
		if diff := c.Score - (c.SuccessTerm + c.LatencyTerm + c.FeeTerm); diff > 1e-9 || diff < -1e-9 {
			t.Errorf("%s: score %f is not the sum of its terms", c.Gateway, c.Score)
		}
	}
	if ranked[0].Gateway != "gateway_b" || ranked[2].Gateway != "gateway_a" {
		t.Errorf("ranking = %v", []string{ranked[0].Gateway, ranked[1].Gateway, ranked[2].Gateway})
	}
}

func TestFailoverOnTechnicalError(t *testing.T) {
	t.Parallel()
	cheap := gw("gateway_b", 150, "error")
	r, _ := newRouter(t, gw("gateway_a", 290, "approve"), cheap)

	res, err := charge(r, 100_00)
	if err != nil || !res.Approved || res.Gateway != "gateway_a" {
		t.Fatalf("got %+v err %v; should fail over to gateway_a", res, err)
	}
	if len(res.Attempts) != 2 || res.Attempts[0].Outcome != payment.AttemptError || res.Attempts[1].Outcome != payment.AttemptApproved {
		t.Fatalf("attempts = %+v", res.Attempts)
	}
}

func TestNoFailoverOnIssuerDecline(t *testing.T) {
	t.Parallel()
	other := gw("gateway_a", 290, "approve")
	r, _ := newRouter(t, other, gw("gateway_b", 150, "decline"))

	res, err := charge(r, 100_00)
	if err != nil || res.Approved || res.DeclineCode != "card_declined" || len(res.Attempts) != 1 {
		t.Fatalf("got %+v err %v", res, err)
	}
	if other.charges.Load() != 0 {
		t.Fatal("a declined charge was retried on another gateway")
	}
}

// A timeout is ambiguous (the capture may have happened), so the router
// must not try another gateway: that could charge the customer twice.
func TestNoFailoverOnTimeout(t *testing.T) {
	t.Parallel()
	other := gw("gateway_a", 290, "approve")
	r, _ := newRouter(t, other, gw("gateway_b", 150, "hang"))

	res, err := charge(r, 100_00)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
	if len(res.Attempts) != 1 || res.Attempts[0].Outcome != payment.AttemptTimeout || other.charges.Load() != 0 {
		t.Fatalf("attempts %+v, other gateway charged %d times", res.Attempts, other.charges.Load())
	}
}

// When the preferred gateway starts failing, scoring moves traffic away
// within a couple of failures: its success EWMA drops below the alternative's.
func TestOutageShiftsTrafficAfterFewFailures(t *testing.T) {
	t.Parallel()
	b := gw("gateway_b", 150, "approve")
	r, _ := newRouter(t, gw("gateway_a", 290, "approve"), b)

	if res, _ := charge(r, 100_00); res.Gateway != "gateway_b" {
		t.Fatalf("baseline should use gateway_b, got %s", res.Gateway)
	}
	b.setMode("error")
	before := b.charges.Load()

	for i := range 20 {
		res, err := charge(r, 100_00)
		if err != nil || res.Gateway != "gateway_a" {
			t.Fatalf("charge %d during outage: %s, err %v", i, res.Gateway, err)
		}
	}
	// With alpha 0.1, b's success EWMA goes 0.95 -> 0.855 -> 0.770. After one
	// failure b (0.808) still outscores a (0.795) on fees; after two (0.757)
	// it does not. The calmer EWMA trades one extra failed call for not
	// overreacting to noise.
	if n := b.charges.Load() - before; n != 2 {
		t.Errorf("gateway_b was called %d times during the outage, want 2 (then scored below gateway_a)", n)
	}
}

// The breaker is the backstop when a failing gateway is still the only
// option: after it trips, the router stops calling the gateway at all.
func TestBreakerStopsCallsToAFailingOnlyGateway(t *testing.T) {
	t.Parallel()
	b := gw("gateway_b", 150, "error")
	r, _ := newRouter(t, b)

	for range 5 {
		if _, err := charge(r, 100_00); !errors.Is(err, gateway.ErrProcessing) {
			t.Fatalf("err = %v, want the gateway's processing error", err)
		}
	}
	if statusOf(r, "gateway_b").Breaker.State != Open {
		t.Fatal("breaker should be open after 5 consecutive failures")
	}
	if _, err := charge(r, 100_00); !errors.Is(err, ErrNoGatewayAvailable) {
		t.Fatalf("err = %v, want ErrNoGatewayAvailable", err)
	}
	if n := b.charges.Load(); n != 5 {
		t.Fatalf("gateway_b called %d times, want 5 (no call once open)", n)
	}
}

func TestRecoveryAfterCooldownViaProbe(t *testing.T) {
	t.Parallel()
	b := gw("gateway_b", 150, "approve")
	r, clk := newRouter(t, gw("gateway_a", 290, "approve"), b)
	for range 5 {
		r.observe(r.byName["gateway_b"], payment.Attempt{Outcome: payment.AttemptError})
	}
	if statusOf(r, "gateway_b").Breaker.State != Open {
		t.Fatal("setup: breaker should be open")
	}
	if res, _ := charge(r, 100_00); res.Gateway != "gateway_a" {
		t.Fatalf("open breaker must be skipped, got %s", res.Gateway)
	}

	clk.Advance(20 * time.Second)
	// b's EWMA is poor, so it ranks last; it is probed anyway because its
	// cooldown is over (probe priority, no exploration needed).
	res, err := charge(r, 100_00)
	if err != nil || res.Gateway != "gateway_b" {
		t.Fatalf("probe went to %s (err %v), want gateway_b", res.Gateway, err)
	}
	st := statusOf(r, "gateway_b")
	if st.Breaker.State != Closed {
		t.Fatalf("successful probe should close the breaker, got %s", st.Breaker.State)
	}
	// Reset to the prior, then the successful probe itself is folded in.
	if st.Live.SuccessRate < DefaultConfig().PriorSuccess {
		t.Fatalf("success EWMA after recovery = %f, want reset to at least the prior", st.Live.SuccessRate)
	}
	// Traffic returns: b is the cheapest again.
	if res, _ := charge(r, 100_00); res.Gateway != "gateway_b" {
		t.Fatalf("after recovery traffic should return to gateway_b, got %s", res.Gateway)
	}
}

// A probe to a gateway that is still down costs one fast failed attempt:
// the payment fails over and succeeds, and the breaker reopens.
func TestFailedProbeFailsOverAndReopens(t *testing.T) {
	t.Parallel()
	b := gw("gateway_b", 150, "error")
	r, clk := newRouter(t, gw("gateway_a", 290, "approve"), b)
	for range 5 {
		r.observe(r.byName["gateway_b"], payment.Attempt{Outcome: payment.AttemptError})
	}
	clk.Advance(20 * time.Second)

	res, err := charge(r, 100_00)
	if err != nil || res.Gateway != "gateway_a" || len(res.Attempts) != 2 || res.Attempts[0].Gateway != "gateway_b" {
		t.Fatalf("probe+failover: gateway %s, attempts %+v, err %v", res.Gateway, res.Attempts, err)
	}
	if st := statusOf(r, "gateway_b"); st.Breaker.State != Open {
		t.Fatalf("failed probe should reopen the breaker, got %s", st.Breaker.State)
	}
	if res, _ := charge(r, 100_00); len(res.Attempts) != 1 {
		t.Fatal("a reopened breaker must not be probed again before its next cooldown")
	}
}

func TestAllGatewaysFailing(t *testing.T) {
	t.Parallel()
	r, _ := newRouter(t, gw("gateway_a", 100, "error"), gw("gateway_b", 200, "error"), gw("gateway_c", 300, "error"), gw("gateway_d", 400, "error"))

	res, err := charge(r, 100_00)
	if err == nil || !errors.Is(err, gateway.ErrProcessing) {
		t.Fatalf("err = %v, want a wrapped processing error", err)
	}
	if len(res.Attempts) != 3 {
		t.Fatalf("attempts = %d, want MaxAttempts (3)", len(res.Attempts))
	}

	// Trip every breaker; then the router fails fast.
	for range 10 {
		charge(r, 100_00)
	}
	if _, err := charge(r, 100_00); !errors.Is(err, ErrNoGatewayAvailable) {
		t.Fatalf("err = %v, want ErrNoGatewayAvailable once every breaker is open", err)
	}
}

func TestRefundGoesToCapturingGatewayIncludingLegacy(t *testing.T) {
	t.Parallel()
	a := gw("gateway_a", 100, "approve")
	legacy := gw("gateway_sim", 100, "approve")
	r, err := New(DefaultConfig(), []Gateway{a}, legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Refund(context.Background(), payment.RefundRequest{Gateway: "gateway_sim", Amount: 1}); err != nil || legacy.refunds.Load() != 1 {
		t.Fatalf("legacy refund: err %v, refunds %d", err, legacy.refunds.Load())
	}
	if _, err := r.Refund(context.Background(), payment.RefundRequest{Gateway: "nope", Amount: 1}); err == nil {
		t.Fatal("refund to an unknown gateway accepted")
	}
	for _, c := range r.Rank(100) {
		if c.Gateway == "gateway_sim" {
			t.Fatal("a legacy gateway was offered new charges")
		}
	}
}

func TestSlowGatewayLosesToFastOneAtEqualCost(t *testing.T) {
	t.Parallel()
	slow := gw("gateway_slow", 200, "approve")
	slow.delay = 0
	r, _ := newRouter(t, gw("gateway_fast", 200, "approve"), slow)
	// Feed observed latencies: fast ~50ms, slow ~900ms.
	for range 20 {
		r.observe(r.byName["gateway_fast"], payment.Attempt{Outcome: payment.AttemptApproved, LatencyMS: 50})
		r.observe(r.byName["gateway_slow"], payment.Attempt{Outcome: payment.AttemptApproved, LatencyMS: 900})
	}
	if best := r.Rank(100_00)[0].Gateway; best != "gateway_fast" {
		t.Fatalf("best = %s, want gateway_fast", best)
	}
}

// Under heavy concurrency with a flaky gateway: no data races, every charge
// ends approved (via failover) and never exceeds MaxAttempts.
func TestConcurrentChargesWithFlakyGateway(t *testing.T) {
	t.Parallel()
	flaky := gw("gateway_b", 150, "error")
	r, _ := newRouter(t, gw("gateway_a", 290, "approve"), flaky, gw("gateway_c", 220, "approve"))

	var wg sync.WaitGroup
	var failed atomic.Int32
	for range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := charge(r, 100_00)
			if err != nil || !res.Approved || len(res.Attempts) > 3 {
				failed.Add(1)
			}
		}()
	}
	wg.Wait()
	if failed.Load() != 0 {
		t.Fatalf("%d charges failed despite healthy alternatives", failed.Load())
	}
}

func statusOf(r *Router, name string) GatewayStatus {
	for _, s := range r.Status(100_00) {
		if s.Name == name {
			return s
		}
	}
	return GatewayStatus{}
}
