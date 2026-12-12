package tests

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/api"
	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
	"github.com/akshatdalakoti-stack/switchyard/internal/fees"
	"github.com/akshatdalakoti-stack/switchyard/internal/httpx"
	"github.com/akshatdalakoti-stack/switchyard/internal/idempotency"
	"github.com/akshatdalakoti-stack/switchyard/internal/ledger"
	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
)

// The harness gateway charges 2.0% + 10; the platform charges 2.9% + 30.
var (
	gatewayFees  = fees.Schedule{BasisPoints: 200, Fixed: 10}
	platformFees = payment.DefaultPricing
)

func (e *env) captured(amount int64) api.PaymentResponse {
	e.t.Helper()
	rec := e.do(http.MethodPost, "/api/v1/payments", paymentBody("tok_visa_success", amount))
	if rec.Code != http.StatusCreated {
		e.t.Fatalf("create payment: %d %s", rec.Code, rec.Body)
	}
	p := decode[api.PaymentResponse](e.t, rec)
	if p.Status != "SUCCESS" {
		e.t.Fatalf("payment status %s", p.Status)
	}
	return p
}

func (e *env) refund(paymentID, key, body string, role auth.Role) *httptest.ResponseRecorder {
	return e.request(http.MethodPost, "/api/v1/payments/"+paymentID+"/refund", body, e.token[role],
		map[string]string{idempotency.HeaderKey: key})
}

func (e *env) entries(query string) api.LedgerEntriesResponse {
	e.t.Helper()
	rec := e.request(http.MethodGet, "/api/v1/ledger/entries?"+query, "", e.token[auth.RoleViewer], nil)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("ledger entries: %d %s", rec.Code, rec.Body)
	}
	return decode[api.LedgerEntriesResponse](e.t, rec)
}

func (e *env) reconcile() ledger.Report {
	e.t.Helper()
	rec := e.request(http.MethodGet, "/api/v1/ledger/reconciliation", "", e.token[auth.RoleViewer], nil)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("reconciliation: %d %s", rec.Code, rec.Body)
	}
	rep := decode[ledger.Report](e.t, rec)
	if !rep.OK {
		for _, c := range rep.Checks {
			if !c.OK {
				e.t.Errorf("reconciliation check %s failed: %v", c.Name, c.Samples)
			}
		}
	}
	return rep
}

func (e *env) detail(id string) api.PaymentDetailResponse {
	e.t.Helper()
	return decode[api.PaymentDetailResponse](e.t, e.request(http.MethodGet, "/api/v1/payments/"+id, "", e.token[auth.RoleViewer], nil))
}

// A captured payment is booked as a balanced four-line journal, with fees
// computed by both fee schedules; a failed payment is not booked at all.
func TestCaptureIsBookedInTheLedger(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	p := e.captured(10_000)
	wantGw, wantPlat := gatewayFees.Fee(10_000), platformFees.Fee(10_000)
	if p.GatewayFee != wantGw || p.PlatformFee != wantPlat {
		t.Fatalf("fees gateway=%d platform=%d, want %d and %d", p.GatewayFee, p.PlatformFee, wantGw, wantPlat)
	}

	got := map[string]int64{}
	var debits, credits int64
	for _, en := range e.entries("payment_id=" + p.ID).Data {
		sign := int64(1)
		if en.Direction == ledger.Credit {
			sign = -1
			credits += en.Amount
		} else {
			debits += en.Amount
		}
		got[en.AccountCode] += sign * en.Amount
	}
	want := map[string]int64{
		"gateway_clearing:gateway_sim":    10_000 - wantGw,
		"gateway_fees:gateway_sim":        wantGw,
		"merchant_payable:mch_acme_store": -(10_000 - wantPlat),
		"platform_revenue":                -wantPlat,
	}
	for code, w := range want {
		if got[code] != w {
			t.Errorf("%s: net %d, want %d", code, got[code], w)
		}
	}
	if debits != 10_000 || credits != 10_000 {
		t.Errorf("journal debits=%d credits=%d, want 10000 each", debits, credits)
	}

	failed := decode[api.PaymentResponse](t, e.do(http.MethodPost, "/api/v1/payments", paymentBody("tok_decline_card_declined", 5_000)))
	if n := len(e.entries("payment_id=" + failed.ID).Data); n != 0 {
		t.Errorf("a declined payment has %d ledger entries, want 0", n)
	}
	e.reconcile()
}

func TestFullRefund(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.captured(4_000)

	// No body: refund everything that is left.
	rec := e.refund(p.ID, uuid.NewString(), "", auth.RoleOperator)
	if rec.Code != http.StatusCreated {
		t.Fatalf("refund: %d %s", rec.Code, rec.Body)
	}
	r := decode[api.RefundResponse](t, rec)
	if r.Status != "SUCCEEDED" || r.Amount != 4_000 || r.GatewayReference == "" {
		t.Fatalf("unexpected refund: %+v", r)
	}

	d := e.detail(p.ID)
	if d.Status != "REFUNDED" || d.RefundedAmount != 4_000 || len(d.Refunds) != 1 {
		t.Fatalf("payment after refund: status=%s refunded=%d refunds=%d", d.Status, d.RefundedAmount, len(d.Refunds))
	}
	last := d.StatusHistory[len(d.StatusHistory)-1]
	if *last.From != payment.StatusSuccess || last.To != payment.StatusRefunded {
		t.Errorf("history does not record the refund transition: %+v", last)
	}

	refundEntries := e.entries("kind=REFUND&payment_id=" + p.ID).Data
	if len(refundEntries) != 2 {
		t.Fatalf("refund journal has %d entries, want 2", len(refundEntries))
	}

	// Fully refunded: nothing more can be refunded.
	again := e.refund(p.ID, uuid.NewString(), "", auth.RoleOperator)
	if again.Code != http.StatusConflict {
		t.Fatalf("refunding a REFUNDED payment: %d, want 409", again.Code)
	}
	e.reconcile()
}

func TestPartialRefundsThenRemainder(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.captured(10_000)

	if rec := e.refund(p.ID, uuid.NewString(), `{"amount":3000,"reason":"one item returned"}`, auth.RoleOperator); rec.Code != http.StatusCreated {
		t.Fatalf("first partial refund: %d %s", rec.Code, rec.Body)
	}
	d := e.detail(p.ID)
	if d.Status != "PARTIALLY_REFUNDED" || d.RefundedAmount != 3_000 {
		t.Fatalf("after 30%%: %s / %d", d.Status, d.RefundedAmount)
	}

	// Asking for more than is left is rejected and tells the client the limit.
	rec := e.refund(p.ID, uuid.NewString(), `{"amount":7001}`, auth.RoleOperator)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("over-refund: %d, want 422", rec.Code)
	}
	if b := decode[httpx.ErrorBody](t, rec); len(b.Error.Details) != 1 || b.Error.Details[0].Field != "amount" {
		t.Fatalf("over-refund error: %+v", b.Error)
	}

	// A second partial refund stays PARTIALLY_REFUNDED.
	if rec := e.refund(p.ID, uuid.NewString(), `{"amount":2000}`, auth.RoleOperator); rec.Code != http.StatusCreated {
		t.Fatalf("second partial refund: %d %s", rec.Code, rec.Body)
	}
	if d := e.detail(p.ID); d.Status != "PARTIALLY_REFUNDED" || d.RefundedAmount != 5_000 {
		t.Fatalf("after 50%%: %s / %d", d.Status, d.RefundedAmount)
	}

	// The remainder, with no amount given.
	rem := decode[api.RefundResponse](t, e.refund(p.ID, uuid.NewString(), `{"reason":"cancel order"}`, auth.RoleOperator))
	if rem.Amount != 5_000 {
		t.Fatalf("remainder refund amount %d, want 5000", rem.Amount)
	}
	if d := e.detail(p.ID); d.Status != "REFUNDED" || d.RefundedAmount != 10_000 || len(d.Refunds) != 3 {
		t.Fatalf("after remainder: %s / %d / %d refunds", d.Status, d.RefundedAmount, len(d.Refunds))
	}
	e.reconcile()
}

func TestRefundRejections(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.captured(1_000)
	failed := decode[api.PaymentResponse](t, e.do(http.MethodPost, "/api/v1/payments", paymentBody("tok_decline_insufficient_funds", 1_000)))

	cases := []struct {
		name      string
		paymentID string
		body      string
		role      auth.Role
		want      int
	}{
		{"failed payment", failed.ID, "", auth.RoleOperator, http.StatusConflict},
		{"unknown payment", uuid.NewString(), "", auth.RoleOperator, http.StatusNotFound},
		{"zero amount", p.ID, `{"amount":0}`, auth.RoleOperator, http.StatusUnprocessableEntity},
		{"negative amount", p.ID, `{"amount":-5}`, auth.RoleOperator, http.StatusUnprocessableEntity},
		{"decimal amount", p.ID, `{"amount":5.5}`, auth.RoleOperator, http.StatusUnprocessableEntity},
		{"viewer may not refund", p.ID, "", auth.RoleViewer, http.StatusForbidden},
		{"bad payment id", "not-a-uuid", "", auth.RoleOperator, http.StatusBadRequest},
	}
	for _, c := range cases {
		if rec := e.refund(c.paymentID, uuid.NewString(), c.body, c.role); rec.Code != c.want {
			t.Errorf("%s: %d, want %d (%s)", c.name, rec.Code, c.want, rec.Body)
		}
	}
	if d := e.detail(p.ID); d.Status != "SUCCESS" || d.RefundedAmount != 0 {
		t.Fatalf("rejected refunds changed the payment: %s / %d", d.Status, d.RefundedAmount)
	}
}

// Twenty concurrent refunds of 10% each, with distinct keys: exactly ten
// succeed and the rest are rejected. Over-refunding is impossible.
func TestConcurrentRefundsCannotOverRefund(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.captured(10_000)

	const n = 20
	var (
		wg           sync.WaitGroup
		mu           sync.Mutex
		ok, rejected int
		unexpected   []string
	)
	start := make(chan struct{})
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rec := e.refund(p.ID, uuid.NewString(), `{"amount":1000}`, auth.RoleOperator)
			mu.Lock()
			defer mu.Unlock()
			switch rec.Code {
			case http.StatusCreated:
				ok++
			case http.StatusUnprocessableEntity, http.StatusConflict:
				rejected++
			default:
				unexpected = append(unexpected, fmt.Sprintf("%d %s", rec.Code, rec.Body))
			}
		}()
	}
	close(start)
	wg.Wait()

	if len(unexpected) > 0 {
		t.Fatalf("unexpected responses: %v", unexpected)
	}
	if ok != 10 || rejected != 10 {
		t.Fatalf("succeeded=%d rejected=%d, want exactly 10 and 10", ok, rejected)
	}
	if d := e.detail(p.ID); d.Status != "REFUNDED" || d.RefundedAmount != 10_000 {
		t.Fatalf("payment ended %s with %d refunded", d.Status, d.RefundedAmount)
	}
	e.reconcile()
}

func TestRefundIdempotency(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.captured(2_000)
	b := e.captured(2_000)
	key := uuid.NewString()

	first := e.refund(a.ID, key, `{"amount":500}`, auth.RoleOperator)
	retry := e.refund(a.ID, key, `{"amount":500}`, auth.RoleOperator)
	if first.Code != http.StatusCreated || retry.Header().Get(idempotency.HeaderReplayed) != "true" || retry.Body.String() != first.Body.String() {
		t.Fatalf("refund retry was not a replay: %d / %d %v", first.Code, retry.Code, retry.Header())
	}
	if d := e.detail(a.ID); d.RefundedAmount != 500 {
		t.Fatalf("retry refunded twice: refunded_amount=%d", d.RefundedAmount)
	}

	// The same key and body against a *different* payment is a different
	// request (the fingerprint covers the concrete path), not a replay.
	other := e.refund(b.ID, key, `{"amount":500}`, auth.RoleOperator)
	if other.Code != http.StatusUnprocessableEntity || decode[httpx.ErrorBody](t, other).Error.Code != apperror.CodeIdempotencyKeyReused {
		t.Fatalf("key reused for another payment: %d %s", other.Code, other.Body)
	}
	if d := e.detail(b.ID); d.RefundedAmount != 0 {
		t.Fatal("payment b was refunded through a reused key")
	}
}

// After a realistic mix of activity, every reconciliation check passes and
// each currency's accounts sum to zero.
func TestLedgerReconcilesAfterMixedActivity(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	for i, amt := range []int64{1_234, 99_999, 50, 7_500, 20_000} {
		p := e.captured(amt)
		switch i % 3 {
		case 0:
			e.refund(p.ID, uuid.NewString(), "", auth.RoleOperator)
		case 1:
			e.refund(p.ID, uuid.NewString(), fmt.Sprintf(`{"amount":%d}`, amt/3), auth.RoleOperator)
		}
	}
	e.do(http.MethodPost, "/api/v1/payments", paymentBody("tok_decline_expired_card", 3_000))

	rep := e.reconcile()
	if rep.Journals == 0 || rep.Entries == 0 {
		t.Fatalf("empty ledger: %+v", rep)
	}

	rec := e.request(http.MethodGet, "/api/v1/ledger/accounts?currency=USD", "", e.token[auth.RoleViewer], nil)
	accs := decode[api.LedgerAccountsResponse](t, rec).Data
	var sum int64
	for _, a := range accs {
		sum += a.Net
	}
	if len(accs) != 4 || sum != 0 {
		t.Fatalf("USD accounts=%d, net sum=%d; want 4 accounts summing to 0", len(accs), sum)
	}
}
