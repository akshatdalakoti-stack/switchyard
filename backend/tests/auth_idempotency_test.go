package tests

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/api"
	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
	"github.com/akshatdalakoti-stack/switchyard/internal/gateway"
	"github.com/akshatdalakoti-stack/switchyard/internal/httpx"
	"github.com/akshatdalakoti-stack/switchyard/internal/idempotency"
	"github.com/akshatdalakoti-stack/switchyard/internal/logger"
	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
)

// ---------------------------------------------------------------------------
// Authentication and role-based access
// ---------------------------------------------------------------------------

func TestAuthenticationRequired(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/payments"},
		{http.MethodPost, "/api/v1/payments"},
		{http.MethodGet, "/api/v1/auth/me"},
		{http.MethodGet, "/api/v1/users"},
	} {
		rec := e.request(tc.method, tc.path, "", "", nil)
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%s %s without token: %d (WWW-Authenticate %q), want 401 with challenge",
				tc.method, tc.path, rec.Code, rec.Header().Get("WWW-Authenticate"))
		}
		rec = e.request(tc.method, tc.path, "", "forged.token.value", nil)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with a forged token: %d, want 401", tc.method, tc.path, rec.Code)
		}
	}

	// Public endpoints stay public.
	if rec := e.request(http.MethodGet, "/api/v1/payment-methods", "", "", nil); rec.Code != http.StatusOK {
		t.Errorf("payment-methods should be public, got %d", rec.Code)
	}
}

func TestRoleBasedAccess(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	key := map[string]string{idempotency.HeaderKey: uuid.NewString()}
	body := paymentBody("tok_visa_success", 1000)

	cases := []struct {
		role         auth.Role
		method, path string
		want         int
	}{
		{auth.RoleViewer, http.MethodGet, "/api/v1/payments", http.StatusOK},
		{auth.RoleViewer, http.MethodPost, "/api/v1/payments", http.StatusForbidden},
		{auth.RoleViewer, http.MethodGet, "/api/v1/users", http.StatusForbidden},
		{auth.RoleOperator, http.MethodPost, "/api/v1/payments", http.StatusCreated},
		{auth.RoleOperator, http.MethodGet, "/api/v1/users", http.StatusForbidden},
		{auth.RoleAdmin, http.MethodGet, "/api/v1/users", http.StatusOK},
	}
	for _, c := range cases {
		b := ""
		if c.method == http.MethodPost {
			b = body
		}
		rec := e.request(c.method, c.path, b, e.token[c.role], key)
		if rec.Code != c.want {
			t.Errorf("%s %s %s: %d, want %d (%s)", c.role, c.method, c.path, rec.Code, c.want, rec.Body)
		}
	}

	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM payments`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("payments = %d (err %v); the viewer's forbidden request must not create one", n, err)
	}
}

func TestMeAndCreatedBy(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	me := decode[api.MeResponse](t, e.request(http.MethodGet, "/api/v1/auth/me", "", e.token[auth.RoleOperator], nil))
	if me.Role != auth.RoleOperator || !slices.Contains(me.Permissions, auth.PermPaymentsWrite) ||
		slices.Contains(me.Permissions, auth.PermUsersManage) {
		t.Fatalf("unexpected /me: %+v", me)
	}

	p := decode[api.PaymentResponse](t, e.do(http.MethodPost, "/api/v1/payments", paymentBody("tok_visa_success", 500)))
	if p.CreatedBy != me.UserID {
		t.Fatalf("created_by = %q, want the operator %q", p.CreatedBy, me.UserID)
	}
}

func TestLoginFailuresAreUniform(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	wrongPw := e.request(http.MethodPost, "/api/v1/auth/login", `{"email":"operator@e2e.test","password":"not the password"}`, "", nil)
	noUser := e.request(http.MethodPost, "/api/v1/auth/login", `{"email":"ghost@e2e.test","password":"not the password"}`, "", nil)
	if wrongPw.Code != http.StatusUnauthorized || noUser.Code != http.StatusUnauthorized {
		t.Fatalf("want 401/401, got %d/%d", wrongPw.Code, noUser.Code)
	}
	a, b := decode[httpx.ErrorBody](t, wrongPw).Error, decode[httpx.ErrorBody](t, noUser).Error
	if a.Code != b.Code || a.Message != b.Message {
		t.Fatalf("login errors differ, which reveals whether the email exists: %+v vs %+v", a, b)
	}
}

// ---------------------------------------------------------------------------
// Idempotency
// ---------------------------------------------------------------------------

func (e *env) countPaymentsWithKey(key string) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM payments WHERE idempotency_key = $1`, key).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func TestIdempotencyKeyRequiredAndValidated(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	body := paymentBody("tok_visa_success", 1000)

	rec := e.request(http.MethodPost, "/api/v1/payments", body, e.token[auth.RoleOperator], nil)
	if rec.Code != http.StatusBadRequest || decode[httpx.ErrorBody](t, rec).Error.Code != apperror.CodeIdempotencyKeyRequired {
		t.Fatalf("missing key: %d %s", rec.Code, rec.Body)
	}
	rec = e.pay("bad key with spaces", body)
	if rec.Code != http.StatusBadRequest || decode[httpx.ErrorBody](t, rec).Error.Code != apperror.CodeIdempotencyKeyInvalid {
		t.Fatalf("invalid key: %d %s", rec.Code, rec.Body)
	}
}

func TestRetryReplaysOriginalResponse(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	key := uuid.NewString()
	body := paymentBody("tok_visa_success", 4200, `"description":"Order #42"`)

	first := e.pay(key, body)
	if first.Code != http.StatusCreated || first.Header().Get(idempotency.HeaderReplayed) != "" {
		t.Fatalf("first request: %d replayed=%q", first.Code, first.Header().Get(idempotency.HeaderReplayed))
	}

	// Same payload re-serialised differently (key order, whitespace) is the
	// same request.
	reformatted := `{ "description": "Order #42", "payment_method": {"token":"tok_visa_success","type":"CARD"},
		"currency":"USD","amount":4200, "customer_id":"cus_1001", "merchant_id":"mch_acme_store" }`
	for _, b := range []string{body, reformatted} {
		retry := e.pay(key, b)
		if retry.Code != first.Code || !bytes.Equal(retry.Body.Bytes(), first.Body.Bytes()) {
			t.Fatalf("retry differs:\nfirst %d %s\nretry %d %s", first.Code, first.Body, retry.Code, retry.Body)
		}
		if retry.Header().Get(idempotency.HeaderReplayed) != "true" || retry.Header().Get("Location") != first.Header().Get("Location") {
			t.Fatalf("replay headers: %v", retry.Header())
		}
	}

	if n := e.countPaymentsWithKey(key); n != 1 {
		t.Fatalf("%d payments for one key, want 1", n)
	}
}

func TestKeyReusedWithDifferentBodyIsRejected(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	key := uuid.NewString()

	if rec := e.pay(key, paymentBody("tok_visa_success", 1000)); rec.Code != http.StatusCreated {
		t.Fatal(rec.Body)
	}
	rec := e.pay(key, paymentBody("tok_visa_success", 9999))
	if rec.Code != http.StatusUnprocessableEntity || decode[httpx.ErrorBody](t, rec).Error.Code != apperror.CodeIdempotencyKeyReused {
		t.Fatalf("want 422 IDEMPOTENCY_KEY_REUSED, got %d %s", rec.Code, rec.Body)
	}
	if n := e.countPaymentsWithKey(key); n != 1 {
		t.Fatalf("%d payments, want 1", n)
	}
}

// A request rejected by validation had no side effects, so its key is
// released and the corrected request can reuse it.
func TestValidationFailureReleasesKey(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	key := uuid.NewString()

	if rec := e.pay(key, paymentBody("tok_visa_success", -1)); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid request: %d", rec.Code)
	}
	if rec := e.pay(key, paymentBody("tok_visa_success", 100)); rec.Code != http.StatusCreated {
		t.Fatalf("corrected request with the same key: %d %s", rec.Code, rec.Body)
	}
}

func TestKeysAreScopedPerUser(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	key := uuid.NewString()
	body := paymentBody("tok_visa_success", 100)

	a := e.request(http.MethodPost, "/api/v1/payments", body, e.token[auth.RoleOperator], map[string]string{idempotency.HeaderKey: key})
	b := e.request(http.MethodPost, "/api/v1/payments", body, e.token[auth.RoleAdmin], map[string]string{idempotency.HeaderKey: key})
	if a.Code != http.StatusCreated || b.Code != http.StatusCreated {
		t.Fatalf("%d / %d", a.Code, b.Code)
	}
	if decode[api.PaymentResponse](t, a).ID == decode[api.PaymentResponse](t, b).ID {
		t.Fatal("two users' identical keys collided")
	}
}

// Thirty clients fire the same key at once against a slow gateway. Exactly
// one payment is created and charged; every other request either waits its
// turn (409, retry later) or gets the replayed response.
func TestConcurrentDuplicateRequests(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, envOptions{gatewayLatency: 80 * time.Millisecond})
	key := uuid.NewString()
	body := paymentBody("tok_visa_success", 7500)

	const n = 30
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		created = map[string]int{} // payment id -> 201 responses
		busy    int
	)
	start := make(chan struct{})
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rec := e.pay(key, body)
			mu.Lock()
			defer mu.Unlock()
			switch rec.Code {
			case http.StatusCreated:
				created[decode[api.PaymentResponse](t, rec).ID]++
			case http.StatusConflict:
				if rec.Header().Get("Retry-After") == "" {
					t.Error("409 without Retry-After")
				}
				busy++
			default:
				t.Errorf("unexpected %d: %s", rec.Code, rec.Body)
			}
		}()
	}
	close(start)
	wg.Wait()

	if len(created) != 1 {
		t.Fatalf("responses referenced %d different payments, want 1: %v", len(created), created)
	}
	if busy == 0 {
		t.Log("no request observed the key in flight (all were replays); still correct")
	}
	if got := e.countPaymentsWithKey(key); got != 1 {
		t.Fatalf("%d payments in the database for one key, want 1", got)
	}

	// After the dust settles, a retry replays the single outcome.
	final := e.pay(key, body)
	if final.Code != http.StatusCreated || final.Header().Get(idempotency.HeaderReplayed) != "true" {
		t.Fatalf("final retry: %d %v", final.Code, final.Header())
	}
}

// Simulated crash: a previous request claimed the key and inserted the
// payment, then the process died before charging it. The key's lease has
// expired. The client's retry must take over and finish *that* payment,
// not create a second one.
func TestRetryAfterCrashResumesTheSamePayment(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	key := uuid.NewString()
	body := paymentBody("tok_visa_success", 3300)
	me := decode[api.MeResponse](t, e.request(http.MethodGet, "/api/v1/auth/me", "", e.token[auth.RoleOperator], nil))

	orphanID := uuid.Must(uuid.NewV7())
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO payments (id, merchant_id, customer_id, amount, currency, method_type, payment_token, status, idempotency_scope, idempotency_key)
		VALUES ($1, 'mch_acme_store', 'cus_1001', 3300, 'USD', 'CARD', 'tok_visa_success', 'PENDING', $2, $3)`,
		orphanID, me.UserID, key); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO idempotency_keys (scope, key, request_hash, request_path, status, locked_until, expires_at)
		VALUES ($1, $2, $3, '/api/v1/payments', 'IN_PROGRESS', now() - interval '1 minute', now() + interval '1 day')`,
		me.UserID, key, idempotency.Fingerprint(http.MethodPost, "/api/v1/payments", []byte(body))); err != nil {
		t.Fatal(err)
	}

	rec := e.pay(key, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("retry after crash: %d %s", rec.Code, rec.Body)
	}
	p := decode[api.PaymentResponse](t, rec)
	if p.ID != orphanID.String() || p.Status != "SUCCESS" {
		t.Fatalf("retry should finish the orphaned payment %s, got %s in %s", orphanID, p.ID, p.Status)
	}
	if n := e.countPaymentsWithKey(key); n != 1 {
		t.Fatalf("%d payments for the key, want 1", n)
	}
}

func TestActiveLeaseReturnsConflict(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	key := uuid.NewString()
	body := paymentBody("tok_visa_success", 100)
	me := decode[api.MeResponse](t, e.request(http.MethodGet, "/api/v1/auth/me", "", e.token[auth.RoleOperator], nil))

	if _, err := e.pool.Exec(context.Background(), `
		INSERT INTO idempotency_keys (scope, key, request_hash, request_path, status, locked_until, expires_at)
		VALUES ($1, $2, $3, '/api/v1/payments', 'IN_PROGRESS', now() + interval '1 minute', now() + interval '1 day')`,
		me.UserID, key, idempotency.Fingerprint(http.MethodPost, "/api/v1/payments", []byte(body))); err != nil {
		t.Fatal(err)
	}

	rec := e.pay(key, body)
	if rec.Code != http.StatusConflict || decode[httpx.ErrorBody](t, rec).Error.Code != apperror.CodeRequestInProgress {
		t.Fatalf("want 409 REQUEST_IN_PROGRESS, got %d %s", rec.Code, rec.Body)
	}
}

// ---------------------------------------------------------------------------
// Stuck-payment recovery against PostgreSQL
// ---------------------------------------------------------------------------

func TestRecovererFinishesStuckPayments(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()

	insert := func(status string, age string) uuid.UUID {
		id := uuid.Must(uuid.NewV7())
		if _, err := e.pool.Exec(ctx, `
			INSERT INTO payments (id, merchant_id, customer_id, amount, currency, method_type, payment_token, status, updated_at)
			VALUES ($1, 'mch_acme_store', 'cus_1', 100, 'USD', 'CARD', 'tok_visa_success', $2, now() - $3::interval)`,
			id, status, age); err != nil {
			t.Fatal(err)
		}
		return id
	}
	stalePending := insert("PENDING", "10 minutes")
	staleProcessing := insert("PROCESSING", "10 minutes")
	fresh := insert("PROCESSING", "1 second")

	sim, _ := gateway.NewSimulator(gateway.Profile{Name: "gateway_sim"})
	r := &payment.Recoverer{
		Service:    payment.NewService(e.store, sim, time.Second),
		Store:      e.store,
		StuckAfter: time.Minute,
		BatchSize:  10,
		Logger:     logger.Discard(),
	}
	if n := r.RecoverOnce(ctx); n != 2 {
		t.Fatalf("recovered %d, want 2", n)
	}

	for id, want := range map[uuid.UUID]payment.Status{
		stalePending:    payment.StatusSuccess,
		staleProcessing: payment.StatusSuccess,
		fresh:           payment.StatusProcessing, // in flight: left alone
	} {
		p, err := e.store.Get(ctx, id)
		if err != nil || p.Status != want {
			t.Errorf("payment %s: %s (err %v), want %s", id, p.Status, err, want)
		}
	}

}
