package tests

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/api"
	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
)

// scrape returns the value of the first series whose line matches all of
// the given label fragments, or -1 if there is none.
func (e *env) scrape(metric string, labels ...string) float64 {
	e.t.Helper()
	rec := httptest.NewRecorder()
	e.metrics.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	line := regexp.MustCompile(`^` + regexp.QuoteMeta(metric) + `(\{[^}]*\})? (\S+)$`)
next:
	for _, l := range strings.Split(rec.Body.String(), "\n") {
		m := line.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		for _, want := range labels {
			if !strings.Contains(m[1], want) {
				continue next
			}
		}
		v, err := strconv.ParseFloat(m[2], 64)
		if err != nil {
			e.t.Fatalf("bad sample %q", l)
		}
		return v
	}
	return -1
}

// Metrics must count each outcome once: a replayed request is a replay, not
// a second payment, and every count matches what the API actually did.
func TestMetricsCountOutcomesOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	key := uuid.NewString()
	first := e.pay(key, paymentBody("tok_visa_success", 2_500))
	if first.Code != http.StatusCreated {
		t.Fatalf("payment: %d %s", first.Code, first.Body)
	}
	if replay := e.pay(key, paymentBody("tok_visa_success", 2_500)); replay.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("second request was not a replay")
	}
	if rec := e.do(http.MethodPost, "/api/v1/payments", paymentBody("tok_decline_insufficient_funds", 1_000)); rec.Code != http.StatusCreated {
		t.Fatalf("declined payment: %d", rec.Code)
	}
	paid := decode[api.PaymentResponse](t, first)
	if rec := e.refund(paid.ID, uuid.NewString(), `{"amount":500}`, auth.RoleOperator); rec.Code != http.StatusCreated {
		t.Fatalf("refund: %d %s", rec.Code, rec.Body)
	}

	checks := []struct {
		name   string
		metric string
		labels []string
		want   float64
	}{
		{"captured payments", "gopaycore_payments_total", []string{`status="SUCCESS"`}, 1},
		{"declined payments", "gopaycore_payments_total", []string{`status="FAILED"`, `failure_code="insufficient_funds"`}, 1},
		{"captured volume", "gopaycore_payments_captured_amount_minor_total", []string{`currency="USD"`}, 2_500},
		{"replays", "gopaycore_idempotency_requests_total", []string{`outcome="replayed"`}, 1},
		{"refunds", "gopaycore_refunds_total", []string{`status="SUCCEEDED"`}, 1},
		{"processing observations", "gopaycore_payment_processing_seconds_count", nil, 2},
		// Three 201 responses (one of them the replay), under the template.
		{"payment requests", "gopaycore_http_requests_total", []string{`route="/api/v1/payments"`, `code="201"`, `method="POST"`}, 3},
		{"refund requests", "gopaycore_http_requests_total", []string{`route="/api/v1/payments/:id/refund"`}, 1},
	}
	for _, c := range checks {
		if got := e.scrape(c.metric, c.labels...); got != c.want {
			t.Errorf("%s: %s%v = %v, want %v", c.name, c.metric, c.labels, got, c.want)
		}
	}
}
