package gateway

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/fees"
	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
)

func newSim(t *testing.T, p Profile) *Simulator {
	t.Helper()
	if p.Name == "" {
		p.Name = "gateway_test"
	}
	s, err := NewSimulator(p)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func charge(s *Simulator, ctx context.Context, token string) (payment.ChargeResult, error) {
	return s.Charge(ctx, payment.ChargeRequest{PaymentID: uuid.New(), Amount: 1000, Currency: "USD", Token: token})
}

func TestChargeOutcomesFollowToken(t *testing.T) {
	t.Parallel()
	s := newSim(t, Profile{})

	res, err := charge(s, context.Background(), "tok_visa_success")
	if err != nil || !res.Approved || res.Reference == "" || res.Gateway != "gateway_test" {
		t.Fatalf("approve: res=%+v err=%v", res, err)
	}

	res, err = charge(s, context.Background(), "tok_decline_insufficient_funds")
	if err != nil || res.Approved || res.DeclineCode != "insufficient_funds" {
		t.Fatalf("decline: res=%+v err=%v", res, err)
	}

	// A card-side processing error is answered like a decline: the gateway
	// is healthy, the issuer is not.
	res, err = charge(s, context.Background(), "tok_error_processing")
	if err != nil || res.Approved || res.DeclineCode != "issuer_unavailable" {
		t.Fatalf("issuer unavailable: res=%+v err=%v", res, err)
	}

	// Gateway-side technical failures come from the profile / simulation.
	if err := s.SetSimulation(Simulation{FailureRate: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err = charge(s, context.Background(), "tok_visa_success"); !errors.Is(err, ErrProcessing) {
		t.Fatalf("injected failure: err=%v", err)
	}
}

func TestTimeoutTokenHonoursDeadline(t *testing.T) {
	t.Parallel()
	s := newSim(t, Profile{})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := charge(s, ctx, "tok_error_gateway_timeout")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("charge did not return promptly after the deadline")
	}
}

func TestLatencyRespectsCancellation(t *testing.T) {
	t.Parallel()
	s := newSim(t, Profile{MinLatency: time.Hour, MaxLatency: time.Hour})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := charge(s, ctx, "tok_visa_success"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
}

func TestFailureRateInjectsTechnicalErrors(t *testing.T) {
	t.Parallel()

	always := newSim(t, Profile{FailureRate: 1})
	if _, err := charge(always, context.Background(), "tok_visa_success"); !errors.Is(err, ErrProcessing) {
		t.Fatalf("FailureRate=1 should always fail, got %v", err)
	}

	// Technical failure must not override an issuer decline: the decline is
	// the more specific, final answer.
	res, err := charge(always, context.Background(), "tok_decline_expired_card")
	if err != nil || res.DeclineCode != "expired_card" {
		t.Fatalf("decline should win over injected failure: res=%+v err=%v", res, err)
	}
}

// Concurrent charges for the same payment ID capture exactly once.
func TestChargeIsIdempotentPerPayment(t *testing.T) {
	t.Parallel()
	s := newSim(t, Profile{MinLatency: time.Millisecond, MaxLatency: 5 * time.Millisecond})

	id := uuid.New()
	refs := make([]string, 50)
	var wg sync.WaitGroup
	for i := range refs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := s.Charge(context.Background(), payment.ChargeRequest{PaymentID: id, Token: "tok_visa_success"})
			if err != nil {
				t.Error(err)
				return
			}
			refs[i] = res.Reference
		}()
	}
	wg.Wait()

	for _, r := range refs {
		if r != refs[0] {
			t.Fatalf("same payment captured with different references: %q vs %q", r, refs[0])
		}
	}
}

func TestNewSimulatorValidatesProfile(t *testing.T) {
	t.Parallel()

	bad := []Profile{
		{},
		{Name: "x", MinLatency: time.Second, MaxLatency: time.Millisecond},
		{Name: "x", FailureRate: 1.5},
	}
	for _, p := range bad {
		if _, err := NewSimulator(p); err == nil {
			t.Errorf("profile %+v should be rejected", p)
		}
	}
}

func TestChargeReportsGatewayFee(t *testing.T) {
	t.Parallel()
	s := newSim(t, Profile{Fees: fees.Schedule{BasisPoints: 200, Fixed: 10}})
	res, err := s.Charge(context.Background(), payment.ChargeRequest{PaymentID: uuid.New(), Amount: 10_000, Token: "tok_visa_success"})
	if err != nil || res.Fee != 210 {
		t.Fatalf("fee = %d (err %v), want 210", res.Fee, err)
	}
	res, _ = s.Charge(context.Background(), payment.ChargeRequest{PaymentID: uuid.New(), Amount: 10_000, Token: "tok_decline_card_declined"})
	if res.Fee != 0 {
		t.Fatalf("declined charge carries a fee: %d", res.Fee)
	}
}

func TestRefundIsIdempotentPerRefundID(t *testing.T) {
	t.Parallel()
	s := newSim(t, Profile{})
	req := payment.RefundRequest{RefundID: uuid.New(), PaymentID: uuid.New(), Amount: 500}
	a, err := s.Refund(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := s.Refund(context.Background(), req)
	if a.Reference == "" || a.Reference != b.Reference {
		t.Fatalf("retried refund produced a new reference: %q vs %q", a.Reference, b.Reference)
	}
	if _, err := s.Refund(context.Background(), payment.RefundRequest{RefundID: uuid.New(), Amount: 0}); err == nil {
		t.Fatal("zero refund accepted")
	}
}
