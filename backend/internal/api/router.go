// Package api is the HTTP transport layer. It maps routes to handlers, decodes
// and validates requests, and encodes responses. Handlers contain no business
// rules: they translate between HTTP and the domain services, which are
// injected through Deps.
package api

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
	"github.com/akshatdalakoti-stack/switchyard/internal/config"
	"github.com/akshatdalakoti-stack/switchyard/internal/health"
	"github.com/akshatdalakoti-stack/switchyard/internal/httpx"
	"github.com/akshatdalakoti-stack/switchyard/internal/middleware"
)

// Deps are the collaborators the HTTP layer needs. Later phases add the
// payment, ledger, fraud and gateway services here.
type Deps struct {
	Config   config.Config
	Logger   *slog.Logger
	Health   *health.Registry
	Started  time.Time
	Payments PaymentService
	Ledger   LedgerService
	Fraud    FraudService
	Gateways GatewayRouter
	// GatewayStats provides persisted gateway statistics (optional).
	GatewayStats GatewayStatsSource
	Auth         AuthService
	// Tokens verifies bearer tokens. Without it no authenticated route is
	// mounted at all (fail closed).
	Tokens middleware.TokenVerifier
	// Idempotency guards POST /payments. Required whenever Payments is set.
	Idempotency gin.HandlerFunc
	// Docs serves the Swagger UI and spec. Nil disables it.
	Docs gin.HandlerFunc
	// Metrics, if set, records every request (Prometheus). It runs outside
	// panic recovery so a recovered panic is counted as the 500 it became.
	Metrics gin.HandlerFunc

	// LoginGuard throttles failed sign-ins (optional; Redis).
	LoginGuard LoginGuard
	// WriteLimiter rate-limits payment and refund creation per user
	// (optional; Redis).
	WriteLimiter     middleware.Allower
	WriteLimitPerMin int
	// Events feeds GET /events/stream (optional; Kafka consumer).
	Events EventSubscriber
	// Analytics serves GET /analytics/overview.
	Analytics AnalyticsService
}

// Route paths that middleware treats specially: health probes (quiet logs)
// and the event stream (long-lived, kept out of latency metrics).
const (
	PathHealth     = "/health"
	PathHealthLive = "/health/live"
	// PathEventStream is the live SSE stream (a long-lived request).
	PathEventStream = "/api/v1/events/stream"
)

// NewRouter builds the Gin engine with middleware and all routes.
//
// Gin's debug/release mode is a process-wide global, so it is set once in
// main (see cmd/api) rather than here.
func NewRouter(d Deps) *gin.Engine {
	r := gin.New()
	// ClientIP() feeds login throttling, fraud rules and logs, so it must not
	// be spoofable: X-Forwarded-For is believed only from the configured
	// proxies (none by default). Config validation has already checked the
	// list, so an error here cannot happen; trust nobody if it somehow does.
	if err := r.SetTrustedProxies(d.Config.HTTP.TrustedProxies); err != nil {
		_ = r.SetTrustedProxies(nil)
	}
	r.HandleMethodNotAllowed = true

	r.Use(middleware.RequestID(d.Logger))
	if d.Metrics != nil {
		r.Use(d.Metrics)
	}
	r.Use(
		middleware.AccessLog(PathHealth, PathHealthLive),
		middleware.Recover(),
		middleware.SecurityHeaders(),
		middleware.BodyLimit(d.Config.HTTP.MaxBodyBytes),
	)

	h := &healthHandler{registry: d.Health, started: d.Started, service: d.Config.Service}
	r.GET(PathHealthLive, h.live)
	r.GET(PathHealth, h.ready)

	if d.Docs != nil {
		r.GET("/swagger/*any", d.Docs)
		r.GET("/docs", func(c *gin.Context) { c.Redirect(http.StatusFound, "/swagger/index.html") })
	}

	v1 := r.Group("/api/v1")
	// Public: reference data and sign-in.
	v1.GET("/payment-methods", listMethods)
	var ah *authHandler
	if d.Auth != nil {
		ah = &authHandler{svc: d.Auth, guard: d.LoginGuard}
		v1.POST("/auth/login", ah.login)
	}

	// Everything else requires a valid bearer token.
	if d.Tokens != nil {
		sec := v1.Group("", middleware.Authenticate(d.Tokens))
		sec.GET("/auth/me", me)

		if ah != nil {
			sec.POST("/users", middleware.Require(auth.PermUsersManage), ah.createUser)
			sec.GET("/users", middleware.Require(auth.PermUsersManage), ah.listUsers)
			sec.PATCH("/users/:id", middleware.Require(auth.PermUsersManage), ah.updateUser)
			sec.POST("/users/:id/revoke-sessions", middleware.Require(auth.PermUsersManage), ah.revokeSessions)
			sec.POST("/auth/logout", ah.logout)
		}

		if d.Payments != nil && d.Idempotency != nil {
			ph := &paymentHandler{svc: d.Payments, fraud: d.Fraud}
			// Order: authorise first (a viewer's request must not claim an
			// idempotency key or use rate-limit budget), then rate-limit,
			// then claim the key, then run the handler.
			limit := func(perm auth.Permission) []gin.HandlerFunc {
				chain := []gin.HandlerFunc{middleware.Require(perm)}
				if d.WriteLimiter != nil && d.WriteLimitPerMin > 0 {
					chain = append(chain, middleware.RateLimit(d.WriteLimiter, "writes", d.WriteLimitPerMin, time.Minute))
				}
				return append(chain, d.Idempotency)
			}
			sec.POST("/payments", append(limit(auth.PermPaymentsWrite), ph.create)...)
			sec.GET("/payments", middleware.Require(auth.PermPaymentsRead), ph.list)
			sec.GET("/payments/:id", middleware.Require(auth.PermPaymentsRead), ph.get)
			sec.POST("/payments/:id/refund", append(limit(auth.PermRefundsWrite), ph.refund)...)
		}

		if d.Analytics != nil {
			sec.GET("/analytics/overview", middleware.Require(auth.PermPaymentsRead), overviewHandler(d.Analytics))
		}

		if d.Events != nil {
			sec.GET("/events/stream", middleware.Require(auth.PermPaymentsRead), streamHandler(d.Events))
		}

		if d.Gateways != nil {
			gh := &gatewayHandler{router: d.Gateways, stats: d.GatewayStats}
			sec.GET("/gateways", middleware.Require(auth.PermGatewaysRead), gh.list)
			sec.PUT("/gateways/:name/simulation", middleware.Require(auth.PermGatewaysManage), gh.simulate)
		}

		if d.Fraud != nil {
			fh := &fraudHandler{svc: d.Fraud}
			sec.GET("/fraud/alerts", middleware.Require(auth.PermFraudRead), fh.alerts)
		}

		if d.Ledger != nil {
			lh := &ledgerHandler{svc: d.Ledger}
			sec.GET("/ledger/accounts", middleware.Require(auth.PermLedgerRead), lh.accounts)
			sec.GET("/ledger/entries", middleware.Require(auth.PermLedgerRead), lh.entries)
			sec.GET("/ledger/reconciliation", middleware.Require(auth.PermLedgerRead), lh.reconcile)
		}
	}

	r.NoRoute(func(c *gin.Context) {
		httpx.Error(c, apperror.NotFound("route"))
	})
	r.NoMethod(func(c *gin.Context) {
		httpx.Error(c, apperror.New(http.StatusMethodNotAllowed, apperror.CodeMethodNotAllowed,
			"method not allowed on this route"))
	})

	return r
}
