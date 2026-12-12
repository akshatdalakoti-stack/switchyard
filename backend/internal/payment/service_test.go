package payment

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/paymethod"
)

// validInput returns a valid request with a fresh idempotency key.
func validInput() CreateInput {
	return CreateInput{
		IdempotencyScope: "user_test",
		IdempotencyKey:   uuid.NewString(),
		MerchantID:       "mch_acme_store",
		CustomerID:       "cus_1001",
		Amount:           2599,
		Currency:         "usd",
		MethodType:       paymethod.TypeCard,
		Token:            "tok_visa_success",
		Description:      "Order #1001",
		Metadata:         map[string]string{"order_id": "1001"},
	}
}

var approve = ChargeResult{Approved: true, Gateway: "gateway_test", Reference: "gateway_test_abc"}

func statusTrail(t *testing.T, s *memStore, id uuid.UUID) []Status {
	t.Helper()
	h, _ := s.History(context.Background(), id)
	out := make([]Status, len(h))
	for i, c := range h {
		out[i] = c.To
	}
	return out
}

func TestCreateSuccessfulPayment(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	svc := NewService(store, &fakeProcessor{result: approve}, time.Second)

	p, err := svc.Create(context.Background(), validInput())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if p.Status != StatusSuccess {
		t.Fatalf("status = %s, want SUCCESS", p.Status)
	}
	if p.Currency != "USD" {
		t.Errorf("currency should be normalised to USD, got %q", p.Currency)
	}
	if p.Gateway != "gateway_test" || p.GatewayReference != "gateway_test_abc" || p.ProcessedAt == nil {
		t.Errorf("success fields not set: %+v", p)
	}
	if p.ID.Version() != 7 {
		t.Errorf("payment IDs should be UUIDv7 (time-ordered), got v%d", p.ID.Version())
	}

	want := []Status{StatusPending, StatusProcessing, StatusSuccess}
	if got := statusTrail(t, store, p.ID); !equalStatuses(got, want) {
		t.Errorf("audit trail = %v, want %v", got, want)
	}
}

func TestCreateDeclinedPayment(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	proc := &fakeProcessor{result: ChargeResult{Gateway: "gateway_test", DeclineCode: "insufficient_funds", DeclineMessage: "Declined: insufficient funds"}}
	svc := NewService(store, proc, time.Second)

	p, err := svc.Create(context.Background(), validInput())
	if err != nil {
		t.Fatalf("a decline is a valid outcome, not an error: %v", err)
	}
	if p.Status != StatusFailed || p.FailureCode != "insufficient_funds" || p.GatewayReference != "" {
		t.Fatalf("unexpected declined payment: %+v", p)
	}
}

func TestCreateGatewayErrorFailsPayment(t *testing.T) {
	t.Parallel()
	svc := NewService(newMemStore(), &fakeProcessor{err: errors.New("503 from provider"), result: ChargeResult{Gateway: "gateway_test"}}, time.Second)

	p, err := svc.Create(context.Background(), validInput())
	if err != nil {
		t.Fatal(err)
	}
	if p.Status != StatusFailed || p.FailureCode != FailureGatewayError {
		t.Fatalf("got %s/%s, want FAILED/gateway_error", p.Status, p.FailureCode)
	}
}

func TestCreateGatewayTimeoutFailsPayment(t *testing.T) {
	t.Parallel()
	svc := NewService(newMemStore(), &fakeProcessor{result: approve, delay: time.Hour}, 30*time.Millisecond)

	start := time.Now()
	p, err := svc.Create(context.Background(), validInput())
	if err != nil {
		t.Fatal(err)
	}
	if p.Status != StatusFailed || p.FailureCode != FailureGatewayTimeout {
		t.Fatalf("got %s/%s, want FAILED/gateway_timeout", p.Status, p.FailureCode)
	}
	if time.Since(start) > time.Second {
		t.Error("gateway timeout was not enforced")
	}
}

// A client that disconnects mid-charge must not leave the payment stuck in
// PROCESSING: processing continues to a terminal state.
func TestClientCancellationDoesNotAbandonPayment(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	svc := NewService(store, &fakeProcessor{result: approve, delay: 100 * time.Millisecond}, time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel() // client hangs up while the gateway is working
	}()

	p, err := svc.Create(ctx, validInput())
	if err != nil {
		t.Fatal(err)
	}
	if p.Status != StatusSuccess {
		t.Fatalf("status = %s, want SUCCESS despite client cancellation", p.Status)
	}
	stored, _ := store.Get(context.Background(), p.ID)
	if stored.Status != StatusSuccess {
		t.Fatalf("stored status = %s", stored.Status)
	}
}

func TestOutcomeNotRecordedReturnsUnavailable(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	store.failTransitionTo = StatusSuccess
	svc := NewService(store, &fakeProcessor{result: approve}, time.Second)

	p, err := svc.Create(context.Background(), validInput())
	ae := apperror.From(err)
	if ae == nil || ae.Status != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %v", err)
	}
	if p.ID == uuid.Nil || p.Status != StatusProcessing {
		t.Fatalf("caller should get the PROCESSING payment so it can query it later, got %+v", p)
	}
}

func TestCreateRejectsInvalidInputWithoutSideEffects(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	proc := &fakeProcessor{result: approve}
	svc := NewService(store, proc, time.Second)

	in := validInput()
	in.Amount = -5
	_, err := svc.Create(context.Background(), in)
	if ae := apperror.From(err); ae == nil || ae.Code != apperror.CodeValidation {
		t.Fatalf("want VALIDATION_FAILED, got %v", err)
	}
	if len(store.payments) != 0 || proc.Calls() != 0 {
		t.Error("invalid input must not create a payment or call the gateway")
	}
}

func TestCreateRejectsUnknownAndSuspendedMerchants(t *testing.T) {
	t.Parallel()
	svc := NewService(newMemStore(), &fakeProcessor{result: approve}, time.Second)

	for merchant, wantIssue := range map[string]string{
		"mch_does_not_exist": "unknown merchant",
		"mch_suspended_demo": "suspended",
	} {
		in := validInput()
		in.MerchantID = merchant
		_, err := svc.Create(context.Background(), in)
		ae := apperror.From(err)
		if ae == nil || ae.Code != apperror.CodeValidation || len(ae.Details) != 1 || !strings.Contains(ae.Details[0].Issue, wantIssue) {
			t.Errorf("%s: want validation error mentioning %q, got %v", merchant, wantIssue, err)
		}
	}
}

// Many concurrent payments: every one reaches a terminal state, IDs are
// unique, and the race detector sees no data races in the service.
func TestConcurrentPayments(t *testing.T) {
	t.Parallel()
	store := newMemStore()
	proc := &fakeProcessor{result: approve, delay: time.Millisecond}
	svc := NewService(store, proc, time.Second)

	const n = 200
	var wg sync.WaitGroup
	ids := make([]uuid.UUID, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := svc.Create(context.Background(), validInput())
			ids[i], errs[i] = p.ID, err
		}()
	}
	wg.Wait()

	seen := map[uuid.UUID]bool{}
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("payment %d: %v", i, errs[i])
		}
		if seen[ids[i]] {
			t.Fatalf("duplicate payment ID %s", ids[i])
		}
		seen[ids[i]] = true
	}
	for _, p := range store.payments {
		if p.Status.InFlight() {
			t.Fatalf("payment %s left in %s", p.ID, p.Status)
		}
	}
	if proc.Calls() != n {
		t.Errorf("gateway calls = %d, want %d (one per payment)", proc.Calls(), n)
	}
}

func TestGetMissingPaymentIsNotFound(t *testing.T) {
	t.Parallel()
	svc := NewService(newMemStore(), &fakeProcessor{}, time.Second)

	_, err := svc.Get(context.Background(), uuid.New())
	if ae := apperror.From(err); ae == nil || ae.Status != http.StatusNotFound {
		t.Fatalf("want 404, got %v", err)
	}
}

func equalStatuses(a, b []Status) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func BenchmarkCreatePayment(b *testing.B) {
	svc := NewService(newMemStore(), &fakeProcessor{result: approve}, time.Second)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := svc.Create(context.Background(), validInput()); err != nil {
			b.Fatal(err)
		}
	}
}
