// Package metrics exposes GoPayCore's Prometheus metrics.
//
// Domain packages do not import Prometheus. Each offers a small hook (an
// Observer interface or an On... callback), and this package implements
// them. Values that already live somewhere (breaker state, outbox backlog,
// stream subscribers) are read when Prometheus scrapes, not copied into
// gauges on every change, so they cannot drift.
//
// Label values are always from small fixed sets (route templates, statuses,
// gateway names, failure codes), never IDs or amounts, so the number of
// series stays bounded.
package metrics

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
)

const namespace = "gopaycore"

// Buckets for durations that are usually tens to hundreds of milliseconds.
var latencyBuckets = []float64{.005, .01, .025, .05, .075, .1, .15, .25, .4, .6, 1, 2.5, 5, 10}

// Metrics holds every collector. Create one per process with New.
type Metrics struct {
	reg *prometheus.Registry

	httpRequests *prometheus.CounterVec
	httpDuration *prometheus.HistogramVec

	payments       *prometheus.CounterVec
	capturedAmount *prometheus.CounterVec
	processing     prometheus.Histogram
	fraud          *prometheus.CounterVec
	refunds        *prometheus.CounterVec

	gatewayCalls   *prometheus.CounterVec
	gatewayLatency *prometheus.HistogramVec

	idempotency *prometheus.CounterVec

	outboxPublished prometheus.Counter
	outboxErrors    *prometheus.CounterVec
}

// New registers all collectors, plus the Go runtime and process collectors,
// on a private registry (not the global default, so tests can create as
// many as they like).
func New() *Metrics {
	reg := prometheus.NewRegistry()
	m := &Metrics{
		reg: reg,
		httpRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "http_requests_total",
			Help: "HTTP requests by method, route template and status code.",
		}, []string{"method", "route", "code"}),
		httpDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "http_request_duration_seconds",
			Help:    "HTTP request latency by method and route template (long-lived streams excluded).",
			Buckets: latencyBuckets,
		}, []string{"method", "route"}),
		payments: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "payments_total",
			Help: "Payments that reached a final status, by status, gateway and failure code.",
		}, []string{"status", "gateway", "failure_code"}),
		capturedAmount: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "payments_captured_amount_minor_total",
			Help: "Captured payment volume in minor units (cents; yen for JPY), by currency.",
		}, []string{"currency"}),
		processing: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace, Name: "payment_processing_seconds",
			Help:    "Time from a payment's creation to its final status.",
			Buckets: latencyBuckets,
		}),
		fraud: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "fraud_screenings_total",
			Help: "Fraud screening verdicts acted on, by risk level and decision.",
		}, []string{"level", "decision"}),
		refunds: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "refunds_total",
			Help: "Refunds that reached a final status.",
		}, []string{"status"}),
		gatewayCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "gateway_calls_total",
			Help: "Gateway charge calls by gateway and outcome (approved, declined, error, timeout).",
		}, []string{"gateway", "outcome"}),
		gatewayLatency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "gateway_call_duration_seconds",
			Help:    "Gateway charge call latency by gateway and outcome.",
			Buckets: latencyBuckets,
		}, []string{"gateway", "outcome"}),
		idempotency: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "idempotency_requests_total",
			Help: "Keyed write requests by how they were handled (started, replayed, in_progress, key_reused).",
		}, []string{"outcome"}),
		outboxPublished: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace, Name: "outbox_events_published_total",
			Help: "Outbox events published to Kafka by this instance's relay.",
		}),
		outboxErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "outbox_publish_errors_total",
			Help: "Failed outbox publish batches; dead_lettered=true when the head event was dead-lettered.",
		}, []string{"dead_lettered"}),
	}
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.httpRequests, m.httpDuration,
		m.payments, m.capturedAmount, m.processing, m.fraud, m.refunds,
		m.gatewayCalls, m.gatewayLatency,
		m.idempotency, m.outboxPublished, m.outboxErrors,
	)
	return m
}

// Registry returns the registry, for tests and extra collectors.
func (m *Metrics) Registry() *prometheus.Registry { return m.reg }

// Handler serves the metrics in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{Registry: m.reg})
}

// Middleware records every request. The route label is Gin's route template
// (/api/v1/payments/:id), never the concrete path, so IDs cannot explode the
// series count; requests matching no route are labelled "unmatched".
// Requests to the routes in longLived (streams) are counted but kept out of
// the latency histogram, where their minutes-long durations would swamp it.
func (m *Metrics) Middleware(longLived ...string) gin.HandlerFunc {
	skip := make(map[string]bool, len(longLived))
	for _, r := range longLived {
		skip[r] = true
	}
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}
		method := c.Request.Method
		m.httpRequests.WithLabelValues(method, route, strconv.Itoa(c.Writer.Status())).Inc()
		if !skip[route] {
			m.httpDuration.WithLabelValues(method, route).Observe(time.Since(start).Seconds())
		}
	}
}

// --- payment.Observer ---------------------------------------------------------

var _ payment.Observer = (*Metrics)(nil)

// PaymentFinished implements payment.Observer.
func (m *Metrics) PaymentFinished(p payment.Payment) {
	m.payments.WithLabelValues(string(p.Status), p.Gateway, p.FailureCode).Inc()
	if p.Status == payment.StatusSuccess {
		m.capturedAmount.WithLabelValues(p.Currency).Add(float64(p.Amount))
	}
	if p.ProcessedAt != nil {
		m.processing.Observe(p.ProcessedAt.Sub(p.CreatedAt).Seconds())
	}
}

// FraudScreened implements payment.Observer.
func (m *Metrics) FraudScreened(level string, blocked bool) {
	decision := "allowed"
	switch {
	case blocked:
		decision = "blocked"
	case level != "LOW":
		decision = "review"
	}
	m.fraud.WithLabelValues(level, decision).Inc()
}

// RefundFinished implements payment.Observer.
func (m *Metrics) RefundFinished(r payment.Refund) {
	m.refunds.WithLabelValues(string(r.Status)).Inc()
}

// --- other hooks --------------------------------------------------------------

// GatewayAttempt records one gateway call (routing.Config.OnAttempt).
func (m *Metrics) GatewayAttempt(a payment.Attempt) {
	outcome := string(a.Outcome)
	m.gatewayCalls.WithLabelValues(a.Gateway, outcome).Inc()
	m.gatewayLatency.WithLabelValues(a.Gateway, outcome).Observe(float64(a.LatencyMS) / 1000)
}

// IdempotencyOutcome records how a keyed request was handled
// (idempotency.Config.Observe).
func (m *Metrics) IdempotencyOutcome(outcome string) {
	m.idempotency.WithLabelValues(outcome).Inc()
}

// OutboxPublished records a published batch (events.RelayConfig.OnPublished).
func (m *Metrics) OutboxPublished(n int) { m.outboxPublished.Add(float64(n)) }

// OutboxPublishError records a failed batch (events.RelayConfig.OnPublishError).
func (m *Metrics) OutboxPublishError(deadLettered bool) {
	m.outboxErrors.WithLabelValues(strconv.FormatBool(deadLettered)).Inc()
}

// --- values read at scrape time -----------------------------------------------

// GatewayState is one gateway's routing state, as the router reports it.
type GatewayState struct {
	Name        string
	Routable    bool
	Breaker     string // CLOSED, HALF_OPEN or OPEN
	Score       float64
	SuccessRate float64
	LatencyMS   float64
}

var breakerStates = []string{"CLOSED", "HALF_OPEN", "OPEN"}

// WatchGateways exports the routing state of each routable gateway:
// breaker state (one series per state, 1 for the current one), routing
// score, and the router's success and latency estimates.
func (m *Metrics) WatchGateways(states func() []GatewayState) {
	breaker := prometheus.NewDesc(namespace+"_gateway_breaker_state",
		"Circuit breaker state: 1 for the gateway's current state, 0 otherwise.", []string{"gateway", "state"}, nil)
	score := prometheus.NewDesc(namespace+"_gateway_routing_score",
		"Routing score for a 100.00 reference charge (higher is preferred).", []string{"gateway"}, nil)
	success := prometheus.NewDesc(namespace+"_gateway_success_estimate",
		"The router's moving estimate of technical success (0-1).", []string{"gateway"}, nil)
	latency := prometheus.NewDesc(namespace+"_gateway_latency_estimate_seconds",
		"The router's moving estimate of response latency.", []string{"gateway"}, nil)

	m.reg.MustRegister(collectorFunc{
		descs: []*prometheus.Desc{breaker, score, success, latency},
		collect: func(ch chan<- prometheus.Metric) {
			for _, g := range states() {
				if !g.Routable {
					continue
				}
				for _, s := range breakerStates {
					v := 0.0
					if s == g.Breaker {
						v = 1
					}
					ch <- prometheus.MustNewConstMetric(breaker, prometheus.GaugeValue, v, g.Name, s)
				}
				ch <- prometheus.MustNewConstMetric(score, prometheus.GaugeValue, g.Score, g.Name)
				ch <- prometheus.MustNewConstMetric(success, prometheus.GaugeValue, g.SuccessRate, g.Name)
				ch <- prometheus.MustNewConstMetric(latency, prometheus.GaugeValue, g.LatencyMS/1000, g.Name)
			}
		},
	})
}

// WatchOutbox exports the outbox backlog. lag is queried once per scrape,
// with a short timeout so a slow database cannot hang the scrape; on error
// the series are omitted, and the scrape still succeeds.
func (m *Metrics) WatchOutbox(lag func(context.Context) (pending int64, oldest time.Duration, err error)) {
	pending := prometheus.NewDesc(namespace+"_outbox_pending_events",
		"Outbox events not yet published.", nil, nil)
	oldest := prometheus.NewDesc(namespace+"_outbox_oldest_pending_seconds",
		"Age of the oldest unpublished outbox event (0 when empty).", nil, nil)
	m.reg.MustRegister(collectorFunc{
		descs: []*prometheus.Desc{pending, oldest},
		collect: func(ch chan<- prometheus.Metric) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			n, age, err := lag(ctx)
			if err != nil {
				return
			}
			ch <- prometheus.MustNewConstMetric(pending, prometheus.GaugeValue, float64(n))
			ch <- prometheus.MustNewConstMetric(oldest, prometheus.GaugeValue, age.Seconds())
		},
	})
}

// WatchConsumer exports the Kafka consumer's lifetime counts.
func (m *Metrics) WatchConsumer(stats func() (consumed, deadLettered int64)) {
	m.reg.MustRegister(
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Namespace: namespace, Name: "events_consumed_total",
			Help: "Kafka events processed by this instance's event-log consumer.",
		}, func() float64 { c, _ := stats(); return float64(c) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Namespace: namespace, Name: "events_dead_lettered_total",
			Help: "Kafka events this instance sent to the dead-letter topic.",
		}, func() float64 { _, d := stats(); return float64(d) }),
	)
}

// WatchStream exports the live SSE stream's subscriber count and how many
// deliveries were dropped for slow subscribers.
func (m *Metrics) WatchStream(subscribers func() int, dropped func() int64) {
	m.reg.MustRegister(
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace: namespace, Name: "stream_subscribers",
			Help: "Open live event streams (dashboard connections).",
		}, func() float64 { return float64(subscribers()) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Namespace: namespace, Name: "stream_dropped_events_total",
			Help: "Live events not delivered because a subscriber was too slow.",
		}, func() float64 { return float64(dropped()) }),
	)
}

// collectorFunc adapts a function to prometheus.Collector.
type collectorFunc struct {
	descs   []*prometheus.Desc
	collect func(chan<- prometheus.Metric)
}

func (c collectorFunc) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range c.descs {
		ch <- d
	}
}

func (c collectorFunc) Collect(ch chan<- prometheus.Metric) { c.collect(ch) }
