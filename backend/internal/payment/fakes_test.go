package payment

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
)

// memStore is an in-memory Store with the same compare-and-set semantics as
// the PostgreSQL implementation. It lets the service's orchestration be tested
// without a database; pgstore has its own integration tests against Postgres.
type memStore struct {
	mu        sync.Mutex
	merchants map[string]Merchant
	payments  map[uuid.UUID]Payment
	history   map[uuid.UUID][]StatusChange
	attempts  map[uuid.UUID][]Attempt

	// failTransitionTo makes Transition fail when moving to this status,
	// simulating a database outage at that step.
	failTransitionTo Status
}

func newMemStore() *memStore {
	return &memStore{
		merchants: map[string]Merchant{
			"mch_acme_store":     {ID: "mch_acme_store", Name: "Acme", Active: true},
			"mch_suspended_demo": {ID: "mch_suspended_demo", Name: "Suspended", Active: false},
		},
		payments: map[uuid.UUID]Payment{},
		history:  map[uuid.UUID][]StatusChange{},
		attempts: map[uuid.UUID][]Attempt{},
	}
}

func (m *memStore) GetMerchant(_ context.Context, id string) (Merchant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mer, ok := m.merchants[id]
	if !ok {
		return Merchant{}, ErrMerchantNotFound
	}
	return mer, nil
}

func (m *memStore) Create(_ context.Context, p *Payment, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.payments {
		if p.IdempotencyKey != "" && existing.IdempotencyScope == p.IdempotencyScope && existing.IdempotencyKey == p.IdempotencyKey {
			return ErrDuplicateIdempotencyKey
		}
	}
	now := time.Now().UTC()
	p.CreatedAt, p.UpdatedAt, p.Version = now, now, 1
	m.payments[p.ID] = *p
	m.history[p.ID] = append(m.history[p.ID], StatusChange{To: p.Status, Reason: reason, CreatedAt: now})
	return nil
}

func (m *memStore) Transition(_ context.Context, id uuid.UUID, from, to Status, upd Update, reason string) (Payment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failTransitionTo != "" && to == m.failTransitionTo {
		return Payment{}, errors.New("simulated database outage")
	}
	p, ok := m.payments[id]
	if !ok {
		return Payment{}, ErrNotFound
	}
	if p.Status != from || !from.CanTransitionTo(to) {
		return Payment{}, ErrStatusConflict
	}
	now := time.Now().UTC()
	p.Status = to
	if upd.FailureCode != "" {
		p.FailureCode, p.FailureMessage = upd.FailureCode, upd.FailureMessage
	}
	if upd.Gateway != "" {
		p.Gateway = upd.Gateway
	}
	if upd.GatewayReference != "" {
		p.GatewayReference = upd.GatewayReference
	}
	if upd.MarkProcessed {
		p.ProcessedAt = &now
	}
	p.Version++
	p.UpdatedAt = now
	m.payments[id] = p
	m.attempts[id] = append(m.attempts[id], upd.Attempts...)
	f := from
	m.history[id] = append(m.history[id], StatusChange{From: &f, To: to, Reason: reason, CreatedAt: now})
	return p, nil
}

func (m *memStore) Get(_ context.Context, id uuid.UUID) (Payment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.payments[id]
	if !ok {
		return Payment{}, ErrNotFound
	}
	return p, nil
}

func (m *memStore) FindByIdempotencyKey(_ context.Context, scope, key string) (Payment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.payments {
		if p.IdempotencyScope == scope && p.IdempotencyKey == key {
			return p, nil
		}
	}
	return Payment{}, ErrNotFound
}

func (m *memStore) ListStuck(_ context.Context, olderThan time.Duration, limit int) ([]Payment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Payment
	cutoff := time.Now().Add(-olderThan)
	for _, p := range m.payments {
		if p.Status.InFlight() && p.UpdatedAt.Before(cutoff) && len(out) < limit {
			out = append(out, p)
		}
	}
	return out, nil
}

// put stores a payment directly, simulating one left behind by a crash.
func (m *memStore) put(p Payment) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.payments[p.ID] = p
}

func (m *memStore) Attempts(_ context.Context, id uuid.UUID) ([]Attempt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Attempt(nil), m.attempts[id]...), nil
}

func (m *memStore) History(_ context.Context, id uuid.UUID) ([]StatusChange, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]StatusChange(nil), m.history[id]...), nil
}

func (m *memStore) List(_ context.Context, f ListFilter) (Page, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var all []Payment
	for _, p := range m.payments {
		all = append(all, p)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].CreatedAt.After(all[j].CreatedAt) })
	if len(all) > f.Limit {
		all = all[:f.Limit]
	}
	return Page{Payments: all}, nil
}

// fakeProcessor returns a fixed result, optionally after a delay.
type fakeProcessor struct {
	result ChargeResult
	err    error
	delay  time.Duration

	mu    sync.Mutex
	calls int
}

func (f *fakeProcessor) Charge(ctx context.Context, _ ChargeRequest) (ChargeResult, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return ChargeResult{Gateway: f.result.Gateway}, ctx.Err()
		}
	}
	return f.result, f.err
}

func (f *fakeProcessor) Refund(context.Context, RefundRequest) (RefundResult, error) {
	return RefundResult{Gateway: f.result.Gateway, Reference: "refund_ref"}, nil
}

func (f *fakeProcessor) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func mustV7(t interface{ Fatal(...any) }) uuid.UUID {
	id, err := uuid.NewV7()
	if err != nil {
		t.Fatal(err)
	}
	return id
}
