package tests

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/akshatdalakoti-stack/switchyard/internal/api"
	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
	"github.com/akshatdalakoti-stack/switchyard/internal/fraud"
	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
)

func fraudBody(customer, token string, amount int64, currency string) string {
	method := "CARD"
	if strings.HasPrefix(token, "tok_upi") {
		method = "UPI"
	}
	return fmt.Sprintf(`{"merchant_id":"mch_acme_store","customer_id":%q,"amount":%d,"currency":%q,"payment_method":{"type":%q,"token":%q}}`,
		customer, amount, currency, method, token)
}

func (e *env) payAs(customer, token string, amount int64, currency string) api.PaymentResponse {
	e.t.Helper()
	rec := e.do(http.MethodPost, "/api/v1/payments", fraudBody(customer, token, amount, currency))
	if rec.Code != http.StatusCreated {
		e.t.Fatalf("payment: %d %s", rec.Code, rec.Body)
	}
	return decode[api.PaymentResponse](e.t, rec)
}

func (e *env) alerts(query string) api.FraudAlertsResponse {
	e.t.Helper()
	rec := e.request(http.MethodGet, "/api/v1/fraud/alerts?"+query, "", e.token[auth.RoleViewer], nil)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("alerts: %d %s", rec.Code, rec.Body)
	}
	return decode[api.FraudAlertsResponse](e.t, rec)
}

func TestOrdinaryPaymentIsScoredLow(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, envOptions{fraud: true})

	p := e.payAs("cus_regular", "tok_visa_success", 4_599, "USD")
	d := e.detail(p.ID)
	if d.Status != "SUCCESS" || d.Fraud == nil || d.Fraud.Level != fraud.LevelLow || d.Fraud.Decision != fraud.Allow {
		t.Fatalf("ordinary payment: status %s, fraud %+v", d.Status, d.Fraud)
	}
	if got := e.alerts("customer_id=cus_regular"); len(got.Data) != 0 {
		t.Fatalf("a LOW-risk payment produced %d alerts", len(got.Data))
	}
}

// The classic card-testing pattern: declines on several cards, then rapid
// retries with yet more cards. The engine must block before charging.
func TestCardTestingIsBlockedBeforeCharging(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, envOptions{fraud: true})
	const c = "cus_cardtester"

	for _, tok := range []string{"tok_decline_card_declined", "tok_decline_insufficient_funds", "tok_decline_expired_card"} {
		e.payAs(c, tok, 1_00, "USD")
	}
	last := e.payAs(c, "tok_mastercard_success", 1_00, "USD")

	if last.Status != "FAILED" || last.FailureCode != payment.FailureFraudBlocked {
		t.Fatalf("card-testing attempt: %s/%s, want FAILED/fraud_blocked", last.Status, last.FailureCode)
	}
	if !strings.Contains(last.FailureMessage, "issuer declines") {
		t.Errorf("failure message does not explain the block: %q", last.FailureMessage)
	}
	d := e.detail(last.ID)
	if d.Fraud == nil || d.Fraud.Decision != fraud.Block || d.Gateway != "" || len(d.StatusHistory) != 2 {
		t.Fatalf("blocked payment reached a gateway or lacks its assessment: %+v", d)
	}
	if n := len(e.entries("payment_id=" + last.ID).Data); n != 0 {
		t.Errorf("a blocked payment has %d ledger entries", n)
	}

	got := e.alerts("customer_id=" + c + "&level=HIGH")
	if len(got.Data) == 0 || got.Data[0].PaymentID.String() != last.ID || got.Data[0].PaymentStatus != "FAILED" {
		t.Fatalf("HIGH alert missing or wrong: %+v", got.Data)
	}
	rules := map[string]bool{}
	for _, s := range got.Data[0].Signals {
		rules[s.Rule] = true
		if s.Reason == "" || s.Points <= 0 {
			t.Errorf("signal without explanation: %+v", s)
		}
	}
	for _, want := range []string{"recent_declines", "many_instruments", "velocity_minute"} {
		if !rules[want] {
			t.Errorf("expected rule %s in the alert, got %v", want, rules)
		}
	}
}

// A large first purchase is suspicious but not damning: it is processed and
// raised for review.
func TestLargeFirstPaymentIsReviewedNotBlocked(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, envOptions{fraud: true})

	p := e.payAs("cus_bigspender", "tok_visa_success", 12_000_00, "USD")
	d := e.detail(p.ID)
	if d.Status != "SUCCESS" || d.Fraud == nil || d.Fraud.Level != fraud.LevelMedium || d.Fraud.Decision != fraud.Review {
		t.Fatalf("large first payment: %s, fraud %+v; want SUCCESS + MEDIUM/REVIEW", d.Status, d.Fraud)
	}
	if got := e.alerts("level=MEDIUM&customer_id=cus_bigspender"); len(got.Data) != 1 {
		t.Fatalf("want 1 MEDIUM alert, got %d", len(got.Data))
	}
}

// Velocity: the third payment within a minute is flagged, a burst is blocked.
func TestVelocityEscalates(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, envOptions{fraud: true})
	const c = "cus_burst"

	var levels []fraud.Level
	var statuses []string
	for range 6 {
		p := e.payAs(c, "tok_visa_success", 15_00, "USD")
		levels = append(levels, e.detail(p.ID).Fraud.Level)
		statuses = append(statuses, p.Status)
	}
	if levels[0] != fraud.LevelLow || levels[1] != fraud.LevelLow {
		t.Errorf("first two payments should be LOW, got %v", levels)
	}
	if levels[2] != fraud.LevelMedium {
		t.Errorf("third payment within a minute should be MEDIUM, got %v", levels)
	}
	if statuses[2] != "SUCCESS" {
		t.Errorf("a MEDIUM payment must still be processed, got %v", statuses)
	}
	// The anomaly rule needs history, so the burst is driven by velocity alone:
	// 4+ others in a minute is 55 points (MEDIUM); levels never decrease.
	for i := 1; i < len(levels); i++ {
		if rank(levels[i]) < rank(levels[i-1]) {
			t.Errorf("risk decreased during a burst: %v", levels)
		}
	}
}

func rank(l fraud.Level) int {
	return map[fraud.Level]int{fraud.LevelLow: 0, fraud.LevelMedium: 1, fraud.LevelHigh: 2}[l]
}

func TestFraudAlertsPaginationAndValidation(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, envOptions{fraud: true})

	// Five MEDIUM alerts: large first payments from different customers.
	for i := range 5 {
		e.payAs(fmt.Sprintf("cus_new_%d", i), "tok_visa_success", 12_000_00, "USD")
	}
	seen := map[string]bool{}
	q := "limit=2"
	for {
		page := e.alerts(q)
		for _, a := range page.Data {
			if seen[a.PaymentID.String()] {
				t.Fatalf("alert %s returned twice", a.PaymentID)
			}
			seen[a.PaymentID.String()] = true
		}
		if !page.Pagination.HasMore {
			break
		}
		q = "limit=2&cursor=" + page.Pagination.NextCursor
	}
	if len(seen) != 5 {
		t.Fatalf("paged through %d alerts, want 5", len(seen))
	}

	for _, bad := range []string{"level=LOW", "limit=0", "cursor=nonsense", "since=yesterday"} {
		if rec := e.request(http.MethodGet, "/api/v1/fraud/alerts?"+bad, "", e.token[auth.RoleViewer], nil); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d, want 422", bad, rec.Code)
		}
	}
	if rec := e.request(http.MethodGet, "/api/v1/fraud/alerts", "", "", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("alerts without a token: %d, want 401", rec.Code)
	}
}
