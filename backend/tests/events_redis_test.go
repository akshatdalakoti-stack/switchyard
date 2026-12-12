package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/api"
	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
	"github.com/akshatdalakoti-stack/switchyard/internal/events"
	"github.com/akshatdalakoti-stack/switchyard/internal/httpx"
	"github.com/akshatdalakoti-stack/switchyard/internal/idempotency"
)

// outbox returns the event types written for a payment, in publish order,
// and their decoded envelopes.
func (e *env) outbox(paymentID string) ([]string, []events.Envelope) {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(),
		`SELECT event_type, payload FROM outbox_events WHERE aggregate_id = $1 ORDER BY seq`, paymentID)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var types []string
	var envs []events.Envelope
	for rows.Next() {
		var typ string
		var payload []byte
		if err := rows.Scan(&typ, &payload); err != nil {
			e.t.Fatal(err)
		}
		env, err := events.Decode(payload)
		if err != nil {
			e.t.Fatalf("outbox row is not a valid envelope: %v", err)
		}
		types, envs = append(types, typ), append(envs, env)
	}
	return types, envs
}

func equal(a, b []string) bool {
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

// Every lifecycle writes exactly the events it should, in order, through the
// outbox and in the same transactions as the state changes.
func TestPaymentLifecycleEvents(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, envOptions{fraud: true})

	ok := e.payAs("cus_events_ok", "tok_visa_success", 2_500, "USD")
	types, envs := e.outbox(ok.ID)
	if !equal(types, []string{"PaymentCreated", "PaymentProcessed"}) {
		t.Fatalf("captured payment events = %v", types)
	}
	var processed events.PaymentData
	_ = json.Unmarshal(envs[1].Data, &processed)
	if processed.Status != "SUCCESS" || processed.Gateway == "" || processed.PlatformFee == 0 || processed.Amount != 2_500 {
		t.Fatalf("PaymentProcessed payload incomplete: %+v", processed)
	}

	declined := e.payAs("cus_events_dec", "tok_decline_card_declined", 2_500, "USD")
	if types, _ := e.outbox(declined.ID); !equal(types, []string{"PaymentCreated", "PaymentFailed"}) {
		t.Fatalf("declined payment events = %v", types)
	}

	// A large first purchase: MEDIUM risk, processed, flagged.
	flagged := e.payAs("cus_events_big", "tok_visa_success", 12_000_00, "USD")
	types, envs = e.outbox(flagged.ID)
	if !equal(types, []string{"PaymentCreated", "FraudDetected", "PaymentProcessed"}) {
		t.Fatalf("flagged payment events = %v", types)
	}
	var fd events.FraudData
	_ = json.Unmarshal(envs[1].Data, &fd)
	if fd.Level != "MEDIUM" || len(fd.Rules) == 0 || fd.CustomerID != "cus_events_big" {
		t.Fatalf("FraudDetected payload: %+v", fd)
	}

	// Refund adds PaymentRefunded.
	if rec := e.refund(ok.ID, uuid.NewString(), `{"amount":1000}`, auth.RoleOperator); rec.Code != http.StatusCreated {
		t.Fatalf("refund: %d", rec.Code)
	}
	types, envs = e.outbox(ok.ID)
	if !equal(types, []string{"PaymentCreated", "PaymentProcessed", "PaymentRefunded"}) {
		t.Fatalf("refunded payment events = %v", types)
	}
	var rd events.RefundData
	_ = json.Unmarshal(envs[2].Data, &rd)
	if rd.Amount != 1_000 || rd.RefundedTotal != 1_000 || rd.PaymentStatus != "PARTIALLY_REFUNDED" || rd.MerchantID != ok.MerchantID {
		t.Fatalf("PaymentRefunded payload: %+v", rd)
	}

	// Rejected requests (validation) write nothing.
	before := 0
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events`).Scan(&before)
	e.do(http.MethodPost, "/api/v1/payments", paymentBody("tok_visa_success", -5))
	after := 0
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events`).Scan(&after)
	if after != before {
		t.Fatalf("a rejected request wrote %d events", after-before)
	}
}

func TestLoginIsThrottledAfterRepeatedFailures(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, envOptions{redis: true})
	bad := `{"email":"operator@e2e.test","password":"wrong password!!"}`

	for i := range 3 {
		if rec := e.request(http.MethodPost, "/api/v1/auth/login", bad, "", nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d: %d", i+1, rec.Code)
		}
	}
	rec := e.request(http.MethodPost, "/api/v1/auth/login", `{"email":"operator@e2e.test","password":"`+testPassword+`"}`, "", nil)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("4th attempt (even with the right password): %d, want 429 with Retry-After", rec.Code)
	}
	if decode[httpx.ErrorBody](t, rec).Error.Code != apperror.CodeRateLimited {
		t.Fatal("wrong error code")
	}
	// Other accounts are unaffected.
	if rec := e.request(http.MethodPost, "/api/v1/auth/login", `{"email":"viewer@e2e.test","password":"`+testPassword+`"}`, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("another account was blocked: %d", rec.Code)
	}
}

func TestPaymentCreationIsRateLimitedPerUser(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, envOptions{redis: true, writeLimit: 3})

	for i := range 3 {
		rec := e.do(http.MethodPost, "/api/v1/payments", paymentBody("tok_visa_success", 100))
		if rec.Code != http.StatusCreated || rec.Header().Get("X-RateLimit-Limit") != "3" {
			t.Fatalf("payment %d: %d (limit header %q)", i+1, rec.Code, rec.Header().Get("X-RateLimit-Limit"))
		}
	}
	rec := e.do(http.MethodPost, "/api/v1/payments", paymentBody("tok_visa_success", 100))
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("4th payment: %d, want 429", rec.Code)
	}
	// The limit is per user: the admin still has budget.
	adm := e.request(http.MethodPost, "/api/v1/payments", paymentBody("tok_visa_success", 100), e.token[auth.RoleAdmin],
		map[string]string{idempotency.HeaderKey: uuid.NewString()})
	if adm.Code != http.StatusCreated {
		t.Fatalf("another user was limited: %d", adm.Code)
	}
	// Reads are not limited.
	if rec := e.do(http.MethodGet, "/api/v1/payments", ""); rec.Code != http.StatusOK {
		t.Fatalf("reads were rate limited: %d", rec.Code)
	}
}

// While a request holds the Redis fast lock, a duplicate is turned away with
// 409 before touching PostgreSQL (no idempotency row, no payment).
func TestIdempotencyFastPathRejectsConcurrentDuplicate(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, envOptions{redis: true})
	me := decode[api.MeResponse](t, e.request(http.MethodGet, "/api/v1/auth/me", "", e.token[auth.RoleOperator], nil))
	key := uuid.NewString()

	// Simulate the first request being in flight by holding its lock.
	lockKey := "idem:" + me.UserID + ":" + key
	tok, ok, err := e.fastLock.TryLock(context.Background(), lockKey, 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("setup lock: %v %v", ok, err)
	}

	rec := e.pay(key, paymentBody("tok_visa_success", 100))
	if rec.Code != http.StatusConflict || decode[httpx.ErrorBody](t, rec).Error.Code != apperror.CodeRequestInProgress {
		t.Fatalf("duplicate during flight: %d %s", rec.Code, rec.Body)
	}
	var rows int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM idempotency_keys WHERE key = $1`, key).Scan(&rows)
	if rows != 0 {
		t.Fatal("the fast path still claimed the key in PostgreSQL")
	}

	_ = e.fastLock.Unlock(context.Background(), lockKey, tok)
	if rec := e.pay(key, paymentBody("tok_visa_success", 100)); rec.Code != http.StatusCreated {
		t.Fatalf("after release: %d", rec.Code)
	}
}
