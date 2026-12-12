package payment

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
)

type fakeScreener struct {
	mu      sync.Mutex
	verdict FraudVerdict
	err     error
	calls   int
}

func (f *fakeScreener) Screen(context.Context, Payment) (FraudVerdict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.verdict, f.err
}

func (f *fakeScreener) set(v FraudVerdict, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.verdict, f.err = v, err
}

func TestHighRiskPaymentIsBlockedBeforeTheGateway(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	proc := &fakeProcessor{result: approve}
	fs := &fakeScreener{verdict: FraudVerdict{Block: true, Score: 85, Level: "HIGH", Summary: "risk score 85 (HIGH): card testing"}}
	svc := NewService(store, proc, time.Second, WithFraudScreening(fs))

	p, err := svc.Create(context.Background(), validInput())
	if err != nil {
		t.Fatal(err)
	}
	if p.Status != StatusFailed || p.FailureCode != FailureFraudBlocked || p.FailureMessage != fs.verdict.Summary {
		t.Fatalf("got %s/%s %q, want FAILED/fraud_blocked with the explanation", p.Status, p.FailureCode, p.FailureMessage)
	}
	if proc.Calls() != 0 {
		t.Fatal("a blocked payment reached the gateway")
	}
	want := []Status{StatusPending, StatusFailed}
	if got := statusTrail(t, store, p.ID); !equalStatuses(got, want) {
		t.Errorf("trail = %v, want %v", got, want)
	}
}

func TestMediumRiskPaymentIsProcessed(t *testing.T) {
	t.Parallel()
	proc := &fakeProcessor{result: approve}
	fs := &fakeScreener{verdict: FraudVerdict{Score: 45, Level: "MEDIUM"}}
	svc := NewService(newMemStore(), proc, time.Second, WithFraudScreening(fs))

	p, err := svc.Create(context.Background(), validInput())
	if err != nil || p.Status != StatusSuccess || proc.Calls() != 1 {
		t.Fatalf("status=%s calls=%d err=%v; MEDIUM should be reviewed, not blocked", p.Status, proc.Calls(), err)
	}
}

// If screening is unavailable the payment must neither be charged unscreened
// nor declined: it waits in PENDING and is finished once screening works.
func TestScreeningOutageLeavesPaymentPending(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	proc := &fakeProcessor{result: approve}
	fs := &fakeScreener{err: errors.New("database unavailable")}
	svc := NewService(store, proc, time.Second, WithFraudScreening(fs))

	p, err := svc.Create(context.Background(), validInput())
	if ae := apperror.From(err); ae == nil || ae.Status != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %v", err)
	}
	if p.Status != StatusPending || proc.Calls() != 0 {
		t.Fatalf("status=%s gateway calls=%d; want PENDING and no charge", p.Status, proc.Calls())
	}

	fs.set(FraudVerdict{Level: "LOW"}, nil) // screening recovers
	final, err := svc.Resume(context.Background(), p)
	if err != nil || final.Status != StatusSuccess {
		t.Fatalf("resume after outage: %s / %v", final.Status, err)
	}
}

// A payment that crashed in PENDING after being assessed as HIGH must stay
// blocked when the recovery worker resumes it.
func TestResumedPaymentIsScreenedAgain(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	proc := &fakeProcessor{result: approve}
	fs := &fakeScreener{verdict: FraudVerdict{Block: true, Score: 90, Level: "HIGH", Summary: "blocked"}}
	svc := NewService(store, proc, time.Second, WithFraudScreening(fs))

	p := stuckPayment(StatusPending, time.Hour)
	store.put(p)
	r := &Recoverer{Service: svc, Store: store, StuckAfter: time.Minute, BatchSize: 10, Logger: discardLogger()}
	r.RecoverOnce(context.Background())

	got, _ := store.Get(context.Background(), p.ID)
	if got.Status != StatusFailed || got.FailureCode != FailureFraudBlocked || proc.Calls() != 0 {
		t.Fatalf("recovered payment: %s/%s, gateway calls %d; it must stay blocked", got.Status, got.FailureCode, proc.Calls())
	}
}
