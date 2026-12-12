package tests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/akshatdalakoti-stack/switchyard/internal/api"
	"github.com/akshatdalakoti-stack/switchyard/internal/httpx"
	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
)

func paymentBody(token string, amount int64, extra ...string) string {
	method := "CARD"
	switch {
	case strings.HasPrefix(token, "tok_upi"):
		method = "UPI"
	case strings.HasPrefix(token, "tok_wallet"):
		method = "WALLET"
	}
	fields := []string{
		`"merchant_id":"mch_acme_store"`,
		`"customer_id":"cus_1001"`,
		fmt.Sprintf(`"amount":%d`, amount),
		`"currency":"USD"`,
		fmt.Sprintf(`"payment_method":{"type":%q,"token":%q}`, method, token),
	}
	return "{" + strings.Join(append(fields, extra...), ",") + "}"
}

func TestCreateSuccessfulPaymentEndToEnd(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	rec := e.do(http.MethodPost, "/api/v1/payments", paymentBody("tok_visa_success", 2599, `"description":"Order #1001"`, `"metadata":{"order_id":"1001"}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body %s", rec.Code, rec.Body)
	}
	p := decode[api.PaymentResponse](t, rec)
	if p.Status != "SUCCESS" || p.Gateway != "gateway_sim" || p.GatewayReference == "" || p.PaymentMethod.Brand != "visa" {
		t.Fatalf("unexpected payment: %+v", p)
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/payments/"+p.ID {
		t.Errorf("Location = %q", loc)
	}

	// The detail endpoint returns the same payment and its full audit trail.
	rec = e.do(http.MethodGet, "/api/v1/payments/"+p.ID, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d", rec.Code)
	}
	d := decode[api.PaymentDetailResponse](t, rec)
	if d.ID != p.ID || len(d.StatusHistory) != 3 || d.StatusHistory[2].To != payment.StatusSuccess {
		t.Fatalf("unexpected detail: %+v", d)
	}
}

func TestDeclinedAndFailedPaymentsEndToEnd(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	cases := map[string]string{
		"tok_decline_insufficient_funds": "insufficient_funds",
		"tok_upi_decline_limit":          "limit_exceeded",
		"tok_error_processing":           "issuer_unavailable",
		"tok_error_gateway_timeout":      payment.FailureGatewayTimeout,
	}
	for token, wantCode := range cases {
		rec := e.do(http.MethodPost, "/api/v1/payments", paymentBody(token, 1000))
		if rec.Code != http.StatusCreated {
			t.Errorf("%s: status = %d, want 201 (a failed payment is still a created resource)", token, rec.Code)
			continue
		}
		p := decode[api.PaymentResponse](t, rec)
		if p.Status != "FAILED" || p.FailureCode != wantCode {
			t.Errorf("%s: got %s/%s, want FAILED/%s", token, p.Status, p.FailureCode, wantCode)
		}
	}
}

func TestRequestValidationEndToEnd(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantField  string
	}{
		// Decimal amounts get a precise message rather than a generic type error.
		{"decimal amount", strings.Replace(paymentBody("tok_visa_success", 100), `"amount":100`, `"amount":25.99`, 1), http.StatusUnprocessableEntity, "amount"},
		{"negative amount", paymentBody("tok_visa_success", -1), http.StatusUnprocessableEntity, "amount"},
		{"unknown token", paymentBody("tok_free_money", 100), http.StatusUnprocessableEntity, "payment_method.token"},
		{"unknown merchant", strings.Replace(paymentBody("tok_visa_success", 100), "mch_acme_store", "mch_ghost_shop", 1), http.StatusUnprocessableEntity, "merchant_id"},
		{"suspended merchant", strings.Replace(paymentBody("tok_visa_success", 100), "mch_acme_store", "mch_suspended_demo", 1), http.StatusUnprocessableEntity, "merchant_id"},
		{"typo field", strings.Replace(paymentBody("tok_visa_success", 100), `"amount"`, `"ammount"`, 1), http.StatusUnprocessableEntity, "ammount"},
		{"raw card number field", paymentBody("tok_visa_success", 100, `"card_number":"4111111111111111"`), http.StatusUnprocessableEntity, "card_number"},
		{"raw card number as token", paymentBody("4111111111111111", 100), http.StatusUnprocessableEntity, "payment_method.token"},
		{"malformed json", `{"amount": `, http.StatusBadRequest, ""},
		{"empty body", "", http.StatusUnsupportedMediaType, ""},
		{"two objects", paymentBody("tok_visa_success", 100) + "{}", http.StatusBadRequest, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := e.do(http.MethodPost, "/api/v1/payments", tc.body)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.wantStatus, rec.Body)
			}
			body := decode[httpx.ErrorBody](t, rec)
			if strings.Contains(rec.Body.String(), "4111111111111111") {
				t.Fatal("response echoes a card number")
			}
			if tc.wantField == "" {
				return
			}
			for _, d := range body.Error.Details {
				if d.Field == tc.wantField {
					return
				}
			}
			t.Fatalf("no error for field %q in %+v", tc.wantField, body.Error.Details)
		})
	}

	// None of the rejected requests may have created a payment.
	list := decode[api.PaymentListResponse](t, e.do(http.MethodGet, "/api/v1/payments", ""))
	if len(list.Data) != 0 {
		t.Fatalf("rejected requests created %d payments", len(list.Data))
	}
}

func TestListPaginationAndFiltersEndToEnd(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	for i := range 12 {
		token := "tok_visa_success"
		if i%3 == 0 {
			token = "tok_decline_card_declined"
		}
		if rec := e.do(http.MethodPost, "/api/v1/payments", paymentBody(token, int64(100*(i+1)))); rec.Code != http.StatusCreated {
			t.Fatalf("seed payment %d: %d %s", i, rec.Code, rec.Body)
		}
	}

	// Walk all pages.
	var all []api.PaymentResponse
	path := "/api/v1/payments?limit=5"
	for {
		rec := e.do(http.MethodGet, path, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("list: %d %s", rec.Code, rec.Body)
		}
		page := decode[api.PaymentListResponse](t, rec)
		all = append(all, page.Data...)
		if !page.Pagination.HasMore {
			break
		}
		path = "/api/v1/payments?limit=5&cursor=" + page.Pagination.NextCursor
	}
	if len(all) != 12 {
		t.Fatalf("paged through %d payments, want 12", len(all))
	}

	failed := decode[api.PaymentListResponse](t, e.do(http.MethodGet, "/api/v1/payments?status=failed&limit=100", ""))
	if len(failed.Data) != 4 {
		t.Errorf("status=failed returned %d, want 4", len(failed.Data))
	}

	ranged := decode[api.PaymentListResponse](t, e.do(http.MethodGet, "/api/v1/payments?min_amount=500&max_amount=800", ""))
	if len(ranged.Data) != 4 {
		t.Errorf("amount range returned %d, want 4", len(ranged.Data))
	}

	for _, bad := range []string{"limit=0", "limit=1000", "status=BOGUS", "cursor=garbage", "created_from=yesterday", "min_amount=ten"} {
		if rec := e.do(http.MethodGet, "/api/v1/payments?"+bad, ""); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: status = %d, want 422", bad, rec.Code)
		}
	}
}

func TestGetPaymentErrorsEndToEnd(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	if rec := e.do(http.MethodGet, "/api/v1/payments/not-a-uuid", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("bad id: %d, want 400", rec.Code)
	}
	if rec := e.do(http.MethodGet, "/api/v1/payments/01938f6e-8a52-7c1e-9d4b-2f6a1c3e5b7d", ""); rec.Code != http.StatusNotFound {
		t.Errorf("missing id: %d, want 404", rec.Code)
	}
}

// Concurrent payment requests through the full stack (HTTP, service,
// database): every request gets a distinct payment in a terminal state.
func TestConcurrentPaymentRequestsEndToEnd(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	const n = 50
	var wg sync.WaitGroup
	ids := make(chan string, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := e.do(http.MethodPost, "/api/v1/payments", paymentBody("tok_visa_success", 500))
			if rec.Code != http.StatusCreated {
				t.Errorf("status %d: %s", rec.Code, rec.Body)
				return
			}
			var p api.PaymentResponse
			_ = json.Unmarshal(rec.Body.Bytes(), &p)
			if p.Status != "SUCCESS" {
				t.Errorf("payment %s ended %s", p.ID, p.Status)
			}
			ids <- p.ID
		}()
	}
	wg.Wait()
	close(ids)

	seen := map[string]bool{}
	for id := range ids {
		if seen[id] {
			t.Fatalf("duplicate payment id %s", id)
		}
		seen[id] = true
	}
	if len(seen) != n {
		t.Fatalf("%d payments created, want %d", len(seen), n)
	}
}

func TestHealthIncludesPostgres(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	rec := e.do(http.MethodGet, "/health", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"postgres":{"status":"up"`) {
		t.Fatalf("health: %d %s", rec.Code, rec.Body)
	}
}

// A decimal amount is the most common integration mistake; the error must say
// how to fix it, not just "wrong type".
func TestDecimalAmountGetsMinorUnitsHint(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	body := strings.Replace(paymentBody("tok_visa_success", 100), `"amount":100`, `"amount":25.99`, 1)
	rec := e.do(http.MethodPost, "/api/v1/payments", body)
	got := decode[httpx.ErrorBody](t, rec)
	if len(got.Error.Details) != 1 || !strings.Contains(got.Error.Details[0].Issue, "minor units") {
		t.Fatalf("want a minor-units hint, got %+v", got.Error.Details)
	}
}
