// Package gateway contains simulated payment gateway providers.
//
// A Simulator behaves like a remote acquirer API: it takes time to answer,
// sometimes fails technically, and returns issuer approvals or declines. The
// business outcome is driven by the payment token (see package paymethod) so
// demos are deterministic; latency and random technical failures are driven by
// the gateway's Profile so different gateways can have different reliability
// characteristics.
package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	randv2 "math/rand/v2"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/fees"
	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
	"github.com/akshatdalakoti-stack/switchyard/internal/paymethod"
)

// ErrProcessing is a technical failure inside the gateway (a 5xx in a real
// integration). The charge was not captured.
var ErrProcessing = errors.New("gateway processing error")

// Profile describes a simulated gateway's operating characteristics.
type Profile struct {
	Name string
	// Each charge takes a uniformly random time in [MinLatency, MaxLatency].
	MinLatency time.Duration
	MaxLatency time.Duration
	// FailureRate is the probability (0-1) that a charge which the issuer
	// would approve fails with ErrProcessing instead, simulating provider
	// instability.
	FailureRate float64
	// Fees is what the gateway charges the platform per successful capture.
	Fees fees.Schedule
}

// Simulator is an in-process fake gateway. It is safe for concurrent use.
type Simulator struct {
	profile Profile
	// random returns a float in [0,1). Defaults to math/rand/v2, whose global
	// functions are safe for concurrent use.
	random func() float64

	mu sync.Mutex
	// captured remembers approved charges by payment ID, making Charge
	// idempotent the way real gateways are when given an idempotency key: a
	// retry of an already-captured payment returns the original capture
	// instead of charging the customer twice.
	captured map[uuid.UUID]string
	// refunded does the same for refunds, keyed by refund ID.
	refunded map[uuid.UUID]string

	simMu sync.RWMutex
	sim   Simulation
}

// Simulation is fault injection applied on top of the profile, adjustable at
// runtime (the admin API uses it to demonstrate failover).
type Simulation struct {
	// Outage makes every call fail fast with ErrProcessing, as if the
	// gateway's endpoint refused connections.
	Outage bool `json:"outage"`
	// FailureRate replaces the profile's technical failure probability.
	FailureRate float64 `json:"failure_rate"`
	// ExtraLatencyMS is added to every call.
	ExtraLatencyMS int64 `json:"extra_latency_ms"`
}

// Validate checks a simulation setting.
func (sim Simulation) Validate() error {
	if sim.FailureRate < 0 || sim.FailureRate > 1 {
		return errors.New("failure_rate must be in [0,1]")
	}
	if sim.ExtraLatencyMS < 0 || sim.ExtraLatencyMS > 30_000 {
		return errors.New("extra_latency_ms must be in [0,30000]")
	}
	return nil
}

// NewSimulator returns a simulator with the given profile.
func NewSimulator(p Profile) (*Simulator, error) {
	if p.Name == "" {
		return nil, errors.New("gateway: profile name is required")
	}
	if p.MinLatency < 0 || p.MaxLatency < p.MinLatency {
		return nil, fmt.Errorf("gateway %s: invalid latency range [%s, %s]", p.Name, p.MinLatency, p.MaxLatency)
	}
	if p.FailureRate < 0 || p.FailureRate > 1 {
		return nil, fmt.Errorf("gateway %s: failure rate must be in [0,1]", p.Name)
	}
	if err := p.Fees.Validate(); err != nil {
		return nil, fmt.Errorf("gateway %s: %w", p.Name, err)
	}
	return &Simulator{
		profile:  p,
		random:   randv2.Float64,
		captured: map[uuid.UUID]string{},
		refunded: map[uuid.UUID]string{},
		sim:      Simulation{FailureRate: p.FailureRate},
	}, nil
}

// Name returns the gateway's name.
func (s *Simulator) Name() string { return s.profile.Name }

// Profile returns the gateway's static profile.
func (s *Simulator) Profile() Profile { return s.profile }

// Fees returns what the gateway charges per capture.
func (s *Simulator) Fees() fees.Schedule { return s.profile.Fees }

// Simulation returns the current fault injection settings.
func (s *Simulator) Simulation() Simulation {
	s.simMu.RLock()
	defer s.simMu.RUnlock()
	return s.sim
}

// SetSimulation replaces the fault injection settings.
func (s *Simulator) SetSimulation(sim Simulation) error {
	if err := sim.Validate(); err != nil {
		return err
	}
	s.simMu.Lock()
	defer s.simMu.Unlock()
	s.sim = sim
	return nil
}

// ErrUnavailable is returned during a simulated outage. It wraps
// ErrProcessing: nothing was captured.
var ErrUnavailable = fmt.Errorf("%w: gateway unreachable", ErrProcessing)

// outage fails fast (a refused connection is quick) when an outage is
// simulated.
func (s *Simulator) outage(ctx context.Context) error {
	if !s.Simulation().Outage {
		return nil
	}
	t := time.NewTimer(5 * time.Millisecond)
	defer t.Stop()
	select {
	case <-t.C:
		return ErrUnavailable
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Charge simulates a charge. It honours ctx: if the deadline passes before
// the gateway "answers", it returns ctx.Err().
func (s *Simulator) Charge(ctx context.Context, req payment.ChargeRequest) (payment.ChargeResult, error) {
	res := payment.ChargeResult{Gateway: s.profile.Name}

	inst, ok := paymethod.Lookup(req.Token)
	if !ok {
		return res, fmt.Errorf("%w: unknown token", ErrProcessing)
	}

	if err := s.outage(ctx); err != nil {
		return res, err
	}

	if inst.Outcome == paymethod.OutcomeGatewayTimeout {
		<-ctx.Done() // never answers
		return res, ctx.Err()
	}

	if err := s.wait(ctx); err != nil {
		return res, err
	}

	if ref, ok := s.previousCapture(req.PaymentID); ok {
		res.Approved = true
		res.Reference = ref
		res.Fee = s.profile.Fees.Fee(req.Amount)
		return res, nil
	}

	switch inst.Outcome {
	case paymethod.OutcomeDecline:
		res.DeclineCode = inst.DeclineCode
		res.DeclineMessage = inst.Description
		return res, nil
	}

	if rate := s.Simulation().FailureRate; rate > 0 && s.random() < rate {
		return res, ErrProcessing
	}

	res.Approved = true
	res.Reference = s.capture(req.PaymentID)
	res.Fee = s.profile.Fees.Fee(req.Amount)
	return res, nil
}

// Refund simulates returning funds for a capture. It is idempotent per
// refund ID and subject to the same latency and failure rate as charges.
func (s *Simulator) Refund(ctx context.Context, req payment.RefundRequest) (payment.RefundResult, error) {
	res := payment.RefundResult{Gateway: s.profile.Name}
	if req.Amount <= 0 {
		return res, fmt.Errorf("%w: refund amount must be positive", ErrProcessing)
	}
	if err := s.outage(ctx); err != nil {
		return res, err
	}
	if err := s.wait(ctx); err != nil {
		return res, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if ref, ok := s.refunded[req.RefundID]; ok {
		res.Reference = ref
		return res, nil
	}
	if rate := s.Simulation().FailureRate; rate > 0 && s.random() < rate {
		return res, ErrProcessing
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	res.Reference = fmt.Sprintf("%s_re_%s", s.profile.Name, hex.EncodeToString(b[:]))
	s.refunded[req.RefundID] = res.Reference
	return res, nil
}

// wait sleeps for a random latency within the profile, returning early with
// ctx.Err() if ctx ends first.
func (s *Simulator) wait(ctx context.Context) error {
	d := s.profile.MinLatency + time.Duration(s.Simulation().ExtraLatencyMS)*time.Millisecond
	if spread := s.profile.MaxLatency - s.profile.MinLatency; spread > 0 {
		d += time.Duration(s.random() * float64(spread))
	}
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Simulator) previousCapture(id uuid.UUID) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ref, ok := s.captured[id]
	return ref, ok
}

func (s *Simulator) capture(id uuid.UUID) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Re-check under the lock: two concurrent charges for the same payment
	// must produce exactly one capture.
	if ref, ok := s.captured[id]; ok {
		return ref
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	ref := fmt.Sprintf("%s_%s", s.profile.Name, hex.EncodeToString(b[:]))
	s.captured[id] = ref
	return ref
}
