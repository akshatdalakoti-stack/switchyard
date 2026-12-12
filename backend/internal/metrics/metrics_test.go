package metrics

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
)

func init() { gin.SetMode(gin.TestMode) }

func TestMiddlewareUsesRouteTemplates(t *testing.T) {
	t.Parallel()
	m := New()
	r := gin.New()
	r.Use(m.Middleware("/stream"))
	r.GET("/payments/:id", func(c *gin.Context) { c.Status(http.StatusOK) })
	r.GET("/stream", func(c *gin.Context) { c.Status(http.StatusOK) })

	for _, path := range []string{"/payments/a", "/payments/b", "/nope", "/stream"} {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}

	if got := testutil.ToFloat64(m.httpRequests.WithLabelValues("GET", "/payments/:id", "200")); got != 2 {
		t.Errorf("requests for /payments/:id = %v, want 2 (IDs must not become labels)", got)
	}
	if got := testutil.ToFloat64(m.httpRequests.WithLabelValues("GET", "unmatched", "404")); got != 1 {
		t.Errorf("unmatched requests = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.httpRequests.WithLabelValues("GET", "/stream", "200")); got != 1 {
		t.Errorf("stream requests = %v, want 1 (still counted)", got)
	}
	// Two histogram series (payments, unmatched); the stream is excluded.
	if n := testutil.CollectAndCount(m.httpDuration); n != 2 {
		t.Errorf("latency series = %d, want 2 (long-lived stream excluded)", n)
	}
}

func TestPaymentOutcomes(t *testing.T) {
	t.Parallel()
	m := New()
	created := time.Now().Add(-300 * time.Millisecond)
	done := created.Add(250 * time.Millisecond)

	m.PaymentFinished(payment.Payment{Status: payment.StatusSuccess, Gateway: "gateway_a", Amount: 2599, Currency: "USD", CreatedAt: created, ProcessedAt: &done})
	m.PaymentFinished(payment.Payment{Status: payment.StatusSuccess, Gateway: "gateway_a", Amount: 1, Currency: "USD", CreatedAt: created, ProcessedAt: &done})
	m.PaymentFinished(payment.Payment{Status: payment.StatusFailed, FailureCode: payment.FailureFraudBlocked, Currency: "EUR", CreatedAt: created, ProcessedAt: &done})

	if got := testutil.ToFloat64(m.payments.WithLabelValues("SUCCESS", "gateway_a", "")); got != 2 {
		t.Errorf("successful payments = %v, want 2", got)
	}
	if got := testutil.ToFloat64(m.payments.WithLabelValues("FAILED", "", "fraud_blocked")); got != 1 {
		t.Errorf("blocked payments = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.capturedAmount.WithLabelValues("USD")); got != 2600 {
		t.Errorf("captured USD = %v minor units, want 2600", got)
	}
	if n := testutil.CollectAndCount(m.capturedAmount); n != 1 {
		t.Errorf("captured volume series = %d, want 1 (failed payments add no volume)", n)
	}
	if n := testutil.CollectAndCount(m.processing); n != 1 {
		t.Errorf("processing histogram missing")
	}
}

func TestFraudDecisions(t *testing.T) {
	t.Parallel()
	m := New()
	m.FraudScreened("LOW", false)
	m.FraudScreened("MEDIUM", false)
	m.FraudScreened("HIGH", true)
	for _, c := range []struct{ level, decision string }{{"LOW", "allowed"}, {"MEDIUM", "review"}, {"HIGH", "blocked"}} {
		if got := testutil.ToFloat64(m.fraud.WithLabelValues(c.level, c.decision)); got != 1 {
			t.Errorf("%s/%s = %v, want 1", c.level, c.decision, got)
		}
	}
}

func TestScrapeTimeCollectors(t *testing.T) {
	t.Parallel()
	m := New()
	m.WatchGateways(func() []GatewayState {
		return []GatewayState{
			{Name: "gateway_a", Routable: true, Breaker: "OPEN", Score: 0.4, SuccessRate: 0.5, LatencyMS: 250},
			{Name: "gateway_sim", Routable: false, Breaker: "CLOSED"},
		}
	})
	lagErr := errors.New("database down")
	fail := false
	m.WatchOutbox(func(context.Context) (int64, time.Duration, error) {
		if fail {
			return 0, 0, lagErr
		}
		return 7, 3 * time.Second, nil
	})
	m.WatchStream(func() int { return 2 }, func() int64 { return 5 })
	m.WatchConsumer(func() (int64, int64) { return 40, 1 })

	want := `
# HELP gopaycore_gateway_breaker_state Circuit breaker state: 1 for the gateway's current state, 0 otherwise.
# TYPE gopaycore_gateway_breaker_state gauge
gopaycore_gateway_breaker_state{gateway="gateway_a",state="CLOSED"} 0
gopaycore_gateway_breaker_state{gateway="gateway_a",state="HALF_OPEN"} 0
gopaycore_gateway_breaker_state{gateway="gateway_a",state="OPEN"} 1
# HELP gopaycore_outbox_pending_events Outbox events not yet published.
# TYPE gopaycore_outbox_pending_events gauge
gopaycore_outbox_pending_events 7
# HELP gopaycore_stream_subscribers Open live event streams (dashboard connections).
# TYPE gopaycore_stream_subscribers gauge
gopaycore_stream_subscribers 2
# HELP gopaycore_events_dead_lettered_total Kafka events this instance sent to the dead-letter topic.
# TYPE gopaycore_events_dead_lettered_total counter
gopaycore_events_dead_lettered_total 1
`
	if err := testutil.GatherAndCompare(m.Registry(), strings.NewReader(want),
		"gopaycore_gateway_breaker_state", "gopaycore_outbox_pending_events",
		"gopaycore_stream_subscribers", "gopaycore_events_dead_lettered_total"); err != nil {
		t.Fatal(err)
	}

	// A failing backlog query drops those series but never fails the scrape.
	fail = true
	n, err := testutil.GatherAndCount(m.Registry(), "gopaycore_outbox_pending_events")
	if err != nil || n != 0 {
		t.Fatalf("with the database down: %d series, err %v (want 0, nil)", n, err)
	}
}

func TestHandlerServesTextFormat(t *testing.T) {
	t.Parallel()
	m := New()
	m.IdempotencyOutcome("replayed")
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{`gopaycore_idempotency_requests_total{outcome="replayed"} 1`, "go_goroutines"} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics output lacks %q", want)
		}
	}
}
