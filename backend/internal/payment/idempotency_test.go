package payment

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A second Create with the same idempotency key returns the first payment
// and does not charge again.
func TestCreateWithDuplicateKeyReturnsOriginal(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	proc := &fakeProcessor{result: approve}
	svc := NewService(store, proc, time.Second)

	in := validInput()
	first, err := svc.Create(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.Create(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID || second.Status != StatusSuccess {
		t.Fatalf("duplicate key produced a different payment: %s vs %s", first.ID, second.ID)
	}
	if len(store.payments) != 1 || proc.Calls() != 1 {
		t.Fatalf("payments=%d gateway calls=%d, want 1 and 1", len(store.payments), proc.Calls())
	}
}

// The same key in a different scope (another client) is a different payment.
func TestIdempotencyKeysAreScoped(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	svc := NewService(store, &fakeProcessor{result: approve}, time.Second)

	a := validInput()
	b := a
	b.IdempotencyScope = "another_client"
	pa, _ := svc.Create(context.Background(), a)
	pb, _ := svc.Create(context.Background(), b)
	if pa.ID == pb.ID || len(store.payments) != 2 {
		t.Fatal("identical keys from different clients must not collide")
	}
}

// 50 goroutines submit the same key at once: one payment, and every caller
// gets that payment back.
func TestConcurrentDuplicateCreatesYieldOnePayment(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	proc := &fakeProcessor{result: approve, delay: 5 * time.Millisecond}
	svc := NewService(store, proc, time.Second)

	in := validInput()
	const n = 50
	ids := make([]uuid.UUID, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := svc.Create(context.Background(), in)
			if err != nil {
				t.Error(err)
				return
			}
			ids[i] = p.ID
		}()
	}
	wg.Wait()

	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("callers received different payments: %s vs %s", id, ids[0])
		}
	}
	if len(store.payments) != 1 {
		t.Fatalf("%d payments created, want 1", len(store.payments))
	}
	// Losers may resume the PROCESSING payment, re-sending the charge with the
	// same payment ID (idempotent at the gateway). What must hold is that
	// exactly one terminal transition was recorded.
	h, _ := store.History(context.Background(), ids[0])
	terminal := 0
	for _, c := range h {
		if c.From != nil && *c.From == StatusProcessing {
			terminal++
		}
	}
	if terminal != 1 {
		t.Fatalf("%d terminal transitions recorded, want exactly 1", terminal)
	}
}

func stuckPayment(status Status, age time.Duration) Payment {
	in := validInput()
	in.Normalize()
	return Payment{
		ID: uuid.Must(uuid.NewV7()), MerchantID: in.MerchantID, CustomerID: in.CustomerID,
		Amount: in.Amount, Currency: in.Currency, Method: Method{Type: in.MethodType, Token: in.Token},
		Status: status, IdempotencyScope: in.IdempotencyScope, IdempotencyKey: in.IdempotencyKey,
		Metadata: map[string]string{}, Version: 1,
		CreatedAt: time.Now().Add(-age), UpdatedAt: time.Now().Add(-age),
	}
}

func TestResumeFinishesPendingAndProcessing(t *testing.T) {
	t.Parallel()
	for _, status := range []Status{StatusPending, StatusProcessing} {
		store := newMemStore()
		svc := NewService(store, &fakeProcessor{result: approve}, time.Second)
		p := stuckPayment(status, time.Minute)
		store.put(p)

		final, err := svc.Resume(context.Background(), p)
		if err != nil || final.Status != StatusSuccess {
			t.Fatalf("resume from %s: status=%s err=%v", status, final.Status, err)
		}
	}
}

// The scenario the recovery worker exists for: the gateway captured the
// payment, but recording the outcome failed. Once the database is back, the
// recoverer finishes the payment.
func TestRecovererFinishesPaymentWhoseOutcomeWasNotRecorded(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	svc := NewService(store, &fakeProcessor{result: approve}, time.Second)

	store.failTransitionTo = StatusSuccess // database "down" for the final write
	p, err := svc.Create(context.Background(), validInput())
	if err == nil || p.Status != StatusProcessing {
		t.Fatalf("setup: want a PROCESSING payment and an error, got %s / %v", p.Status, err)
	}

	store.mu.Lock()
	store.failTransitionTo = "" // database recovers
	stored := store.payments[p.ID]
	stored.UpdatedAt = time.Now().Add(-time.Hour) // and time passes
	store.payments[p.ID] = stored
	store.mu.Unlock()

	r := &Recoverer{Service: svc, Store: store, StuckAfter: time.Minute, BatchSize: 10, Logger: discardLogger()}
	if n := r.RecoverOnce(context.Background()); n != 1 {
		t.Fatalf("recovered %d payments, want 1", n)
	}
	final, _ := store.Get(context.Background(), p.ID)
	if final.Status != StatusSuccess {
		t.Fatalf("status = %s, want SUCCESS", final.Status)
	}
}

func TestRecovererIgnoresRecentPayments(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	proc := &fakeProcessor{result: approve}
	svc := NewService(store, proc, time.Second)
	store.put(stuckPayment(StatusProcessing, time.Second)) // still in flight

	r := &Recoverer{Service: svc, Store: store, StuckAfter: time.Minute, BatchSize: 10, Logger: discardLogger()}
	if n := r.RecoverOnce(context.Background()); n != 0 || proc.Calls() != 0 {
		t.Fatalf("recoverer touched an in-flight payment (recovered=%d calls=%d)", n, proc.Calls())
	}
}
