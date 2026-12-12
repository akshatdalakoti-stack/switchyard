// Package routing chooses which payment gateway processes each charge.
//
// The Router implements payment.Processor, so the payment engine is unaware
// that several gateways exist. For every charge it:
//
//  1. Scores each routable gateway whose circuit breaker admits traffic:
//
//     score = w_success * successRate                      (EWMA of technical success)
//     + w_latency * (1 - min(1, latency / budget))    (EWMA latency)
//     + w_fee     * (1 - min(1, feeRate / budget))    (fee for *this* amount)
//
//  2. Tries the best one. With a small probability it explores the
//     runner-up instead, so the statistics of gateways not currently chosen
//     stay fresh. A gateway whose breaker cooldown has ended is tried first
//     (one recovery probe at a time): if it is still down, failover makes
//     the cost a single fast failed attempt; if it is back, the probe
//     closes the breaker and its outage-era statistics are reset.
//
//  3. Fails over only when the outcome is definitely "not captured":
//
//     approved          -> done
//     issuer declined   -> done; a decline is the issuer's answer, and
//     retrying it elsewhere looks like card testing
//     technical error   -> next gateway (the gateway refused the request)
//     timeout           -> stop; the capture may have happened, and
//     charging another gateway could double-charge.
//     The payment fails as gateway_timeout and the
//     breaker learns the gateway is slow.
//
// Every outcome feeds the gateway's circuit breaker and EWMA statistics,
// which is how traffic shifts away from a failing gateway within a few
// requests and back once its breaker's probe succeeds.
package routing

import (
	"context"
	"errors"
	"fmt"
	randv2 "math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/akshatdalakoti-stack/switchyard/internal/fees"
	"github.com/akshatdalakoti-stack/switchyard/internal/gateway"
	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
)

// Gateway is a payment gateway the router can use. *gateway.Simulator
// implements it.
type Gateway interface {
	Name() string
	Fees() fees.Schedule
	Charge(ctx context.Context, req payment.ChargeRequest) (payment.ChargeResult, error)
	Refund(ctx context.Context, req payment.RefundRequest) (payment.RefundResult, error)
}

// Simulatable is implemented by simulated gateways that support fault
// injection.
type Simulatable interface {
	Simulation() gateway.Simulation
	SetSimulation(gateway.Simulation) error
}

// Weights balance the scoring terms. They should sum to 1.
type Weights struct {
	Success float64 `json:"success"`
	Latency float64 `json:"latency"`
	Fee     float64 `json:"fee"`
}

// Config tunes the router.
type Config struct {
	Weights Weights
	// LatencyBudget: an EWMA latency at or above it scores zero headroom.
	LatencyBudget time.Duration
	// FeeBudget: a fee at or above this fraction of the amount scores zero.
	FeeBudget float64
	// EWMAAlpha is the weight of the newest observation (0-1).
	EWMAAlpha float64
	// Exploration is the probability of trying the runner-up.
	Exploration float64
	// AttemptTimeout bounds each gateway call; the caller's context still
	// bounds the whole charge.
	AttemptTimeout time.Duration
	// MaxAttempts caps failover.
	MaxAttempts int
	Breaker     BreakerConfig
	// Priors for a gateway with no history yet.
	PriorSuccess float64
	PriorLatency time.Duration
	// OnAttempt, if set, is called after every gateway call (for metrics).
	// It must be fast and must not block.
	OnAttempt func(payment.Attempt)
}

// DefaultConfig: reliability first, then cost, then speed.
func DefaultConfig() Config {
	return Config{
		Weights:        Weights{Success: 0.6, Latency: 0.15, Fee: 0.25},
		LatencyBudget:  time.Second,
		FeeBudget:      0.05,
		EWMAAlpha:      0.1,
		Exploration:    0.05,
		AttemptTimeout: 3 * time.Second,
		MaxAttempts:    3,
		Breaker:        DefaultBreakerConfig(),
		PriorSuccess:   0.95,
		PriorLatency:   200 * time.Millisecond,
	}
}

// ErrNoGatewayAvailable means every gateway's breaker is open.
var ErrNoGatewayAvailable = errors.New("routing: no gateway available (all circuit breakers open)")

type member struct {
	gw       Gateway
	routable bool
	breaker  *Breaker

	mu        sync.Mutex
	success   float64 // EWMA of technical success (1 = answered, 0 = error/timeout)
	latencyMS float64 // EWMA latency
	counters  Counters
}

// Counters are lifetime call counts since process start.
type Counters struct {
	Attempts int64 `json:"attempts"`
	Approved int64 `json:"approved"`
	Declined int64 `json:"declined"`
	Errors   int64 `json:"errors"`
	Timeouts int64 `json:"timeouts"`
}

// Router routes charges across gateways. It is safe for concurrent use.
type Router struct {
	cfg     Config
	members []*member
	byName  map[string]*member
	random  func() float64
	now     func() time.Time
}

// New builds a router. routable gateways receive new charges; legacy ones
// only serve refunds for payments they captured earlier.
func New(cfg Config, routable []Gateway, legacy ...Gateway) (*Router, error) {
	if len(routable) == 0 {
		return nil, errors.New("routing: at least one routable gateway is required")
	}
	r := &Router{cfg: cfg, byName: map[string]*member{}, random: randv2.Float64, now: time.Now}
	add := func(g Gateway, routable bool) error {
		if _, dup := r.byName[g.Name()]; dup {
			return fmt.Errorf("routing: duplicate gateway %q", g.Name())
		}
		m := &member{
			gw: g, routable: routable,
			breaker:   NewBreaker(cfg.Breaker, func() time.Time { return r.now() }),
			success:   cfg.PriorSuccess,
			latencyMS: float64(cfg.PriorLatency.Milliseconds()),
		}
		r.members = append(r.members, m)
		r.byName[g.Name()] = m
		return nil
	}
	for _, g := range routable {
		if err := add(g, true); err != nil {
			return nil, err
		}
	}
	for _, g := range legacy {
		if err := add(g, false); err != nil {
			return nil, err
		}
	}
	return r, nil
}

var _ payment.Processor = (*Router)(nil)

// Candidate is a scored gateway for one charge.
type Candidate struct {
	Gateway         string  `json:"gateway"`
	Score           float64 `json:"score"`
	SuccessRate     float64 `json:"success_rate"`
	LatencyMS       float64 `json:"latency_ms"`
	FeeRate         float64 `json:"fee_rate"`
	SuccessTerm     float64 `json:"success_term"`
	LatencyTerm     float64 `json:"latency_term"`
	FeeTerm         float64 `json:"fee_term"`
	BreakerAdmitted bool    `json:"breaker_admitting"`
	m               *member
}

// Rank scores the routable gateways for a charge of amount, best first.
// Gateways whose breaker is open (cooldown not over) are excluded.
func (r *Router) Rank(amount int64) []Candidate {
	var out []Candidate
	for _, m := range r.members {
		if !m.routable {
			continue
		}
		c := r.score(m, amount)
		if !c.BreakerAdmitted {
			continue
		}
		out = append(out, c)
	}
	slices.SortStableFunc(out, func(a, b Candidate) int {
		switch {
		case a.Score > b.Score:
			return -1
		case a.Score < b.Score:
			return 1
		}
		return strings.Compare(a.Gateway, b.Gateway)
	})
	return out
}

func (r *Router) score(m *member, amount int64) Candidate {
	m.mu.Lock()
	success, latency := m.success, m.latencyMS
	m.mu.Unlock()

	feeRate := 0.0
	if amount > 0 {
		feeRate = float64(m.gw.Fees().Fee(amount)) / float64(amount)
	}
	latencyHeadroom := 1 - min(1, latency/float64(r.cfg.LatencyBudget.Milliseconds()))
	feeHeadroom := 1 - min(1, feeRate/r.cfg.FeeBudget)
	w := r.cfg.Weights
	c := Candidate{
		Gateway:     m.gw.Name(),
		SuccessRate: success,
		LatencyMS:   latency,
		FeeRate:     feeRate,
		SuccessTerm: w.Success * success,
		LatencyTerm: w.Latency * latencyHeadroom,
		FeeTerm:     w.Fee * feeHeadroom,
		m:           m,
	}
	c.Score = c.SuccessTerm + c.LatencyTerm + c.FeeTerm
	c.BreakerAdmitted = m.breaker.Snapshot().State != Open
	return c
}

// Charge implements payment.Processor.
func (r *Router) Charge(ctx context.Context, req payment.ChargeRequest) (payment.ChargeResult, error) {
	ranked := r.Rank(req.Amount)
	if len(ranked) > 1 && r.cfg.Exploration > 0 && r.random() < r.cfg.Exploration {
		i := 1 + int(r.random()*float64(len(ranked)-1))
		i = min(i, len(ranked)-1)
		ranked[0], ranked[i] = ranked[i], ranked[0]
	}
	// Recovery probes go first. Without this, a gateway that recovered
	// would wait for random exploration to be retried at all.
	for i, c := range ranked {
		if i > 0 && c.m.breaker.ProbeReady() {
			copy(ranked[1:i+1], ranked[0:i])
			ranked[0] = c
			break
		}
	}

	var (
		attempts []payment.Attempt
		last     payment.ChargeResult
		lastErr  error
	)
	for _, c := range ranked {
		if len(attempts) >= r.cfg.MaxAttempts || ctx.Err() != nil {
			break
		}
		m := c.m
		if !m.breaker.Allow() {
			continue // raced with the breaker opening, or another probe is in flight
		}

		actx, cancel := context.WithTimeout(ctx, r.cfg.AttemptTimeout)
		start := r.now()
		res, err := m.gw.Charge(actx, req)
		latency := r.now().Sub(start)
		cancel()

		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			// The caller gave up; this says nothing about the gateway.
			m.breaker.Release()
			res.Attempts = attempts
			return res, err
		}

		a := payment.Attempt{Gateway: m.gw.Name(), LatencyMS: latency.Milliseconds(), StartedAt: start.UTC()}
		switch {
		case err == nil && res.Approved:
			a.Outcome = payment.AttemptApproved
		case err == nil:
			a.Outcome, a.Error = payment.AttemptDeclined, res.DeclineCode
		case errors.Is(err, context.DeadlineExceeded):
			a.Outcome, a.Error = payment.AttemptTimeout, fmt.Sprintf("no answer after %s", latency.Round(time.Millisecond))
		default:
			a.Outcome, a.Error = payment.AttemptError, err.Error()
		}
		attempts = append(attempts, a)
		r.observe(m, a)

		switch a.Outcome {
		case payment.AttemptApproved, payment.AttemptDeclined:
			res.Attempts = attempts
			return res, nil
		case payment.AttemptTimeout:
			// Ambiguous: never fail over (see package doc).
			res.Attempts = attempts
			return res, fmt.Errorf("%w: gateway %s did not answer in time", context.DeadlineExceeded, m.gw.Name())
		}
		last, lastErr = res, err
	}

	if len(attempts) == 0 {
		return payment.ChargeResult{}, ErrNoGatewayAvailable
	}
	last.Attempts = attempts
	return last, fmt.Errorf("routing: %d gateway(s) failed, last error: %w", len(attempts), lastErr)
}

// observe updates breaker and EWMA statistics with one outcome.
func (r *Router) observe(m *member, a payment.Attempt) {
	if r.cfg.OnAttempt != nil {
		r.cfg.OnAttempt(a)
	}
	failure := a.Outcome == payment.AttemptError || a.Outcome == payment.AttemptTimeout
	recovered := m.breaker.Record(failure)

	alpha := r.cfg.EWMAAlpha
	m.mu.Lock()
	defer m.mu.Unlock()
	if recovered {
		// A successful probe proves the gateway is back. Its success EWMA
		// still reflects the outage, which would keep it ranked last for
		// hundreds of payments; start it again from the prior instead.
		m.success = r.cfg.PriorSuccess
	}
	ok := 1.0
	if failure {
		ok = 0
	}
	m.success = alpha*ok + (1-alpha)*m.success
	// Latency measures how fast the gateway *answers*. A timeout's duration
	// is just the router's own deadline, so it is reflected in the success
	// rate only; feeding it into latency would let one hung call add
	// seconds to the average.
	if a.Outcome != payment.AttemptTimeout {
		m.latencyMS = alpha*float64(a.LatencyMS) + (1-alpha)*m.latencyMS
	}
	m.counters.Attempts++
	switch a.Outcome {
	case payment.AttemptApproved:
		m.counters.Approved++
	case payment.AttemptDeclined:
		m.counters.Declined++
	case payment.AttemptError:
		m.counters.Errors++
	case payment.AttemptTimeout:
		m.counters.Timeouts++
	}
}

// Refund implements payment.Processor. A refund must go to the gateway that
// captured the payment, so it bypasses scoring and breakers.
func (r *Router) Refund(ctx context.Context, req payment.RefundRequest) (payment.RefundResult, error) {
	m, ok := r.byName[req.Gateway]
	if !ok {
		return payment.RefundResult{}, fmt.Errorf("%w: unknown gateway %q", gateway.ErrProcessing, req.Gateway)
	}
	return m.gw.Refund(ctx, req)
}

// GatewayStatus is the live view of one gateway.
type GatewayStatus struct {
	Name     string          `json:"name"`
	Routable bool            `json:"routable"`
	Fees     fees.Schedule   `json:"fees"`
	Breaker  BreakerSnapshot `json:"breaker"`
	Live     Candidate       `json:"live"`
	Counters Counters        `json:"counters"`
	// Simulation is set for simulated gateways.
	Simulation *gateway.Simulation `json:"simulation,omitempty"`
}

// Status reports every gateway, scored for a charge of referenceAmount.
func (r *Router) Status(referenceAmount int64) []GatewayStatus {
	out := make([]GatewayStatus, 0, len(r.members))
	for _, m := range r.members {
		m.mu.Lock()
		counters := m.counters
		m.mu.Unlock()
		s := GatewayStatus{
			Name: m.gw.Name(), Routable: m.routable, Fees: m.gw.Fees(),
			Breaker: m.breaker.Snapshot(), Live: r.score(m, referenceAmount), Counters: counters,
		}
		if sim, ok := m.gw.(Simulatable); ok {
			v := sim.Simulation()
			s.Simulation = &v
		}
		out = append(out, s)
	}
	return out
}

// ErrUnknownGateway is returned for a gateway name the router does not have.
var ErrUnknownGateway = errors.New("routing: unknown gateway")

// ErrNotSimulated is returned when fault injection is requested for a real
// (non-simulated) gateway.
var ErrNotSimulated = errors.New("routing: gateway does not support simulation")

// SetSimulation changes a simulated gateway's fault injection.
func (r *Router) SetSimulation(name string, sim gateway.Simulation) error {
	m, ok := r.byName[name]
	if !ok {
		return ErrUnknownGateway
	}
	s, ok := m.gw.(Simulatable)
	if !ok {
		return ErrNotSimulated
	}
	return s.SetSimulation(sim)
}
