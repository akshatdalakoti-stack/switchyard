// Package tests holds end-to-end tests: real HTTP router, real auth, real
// idempotency engine, real payment service and PostgreSQL store, and the
// gateway simulator, wired the same way cmd/api wires them. Each test gets an
// isolated database schema.
package tests

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/akshatdalakoti-stack/switchyard/internal/analytics"
	"github.com/akshatdalakoti-stack/switchyard/internal/api"
	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
	"github.com/akshatdalakoti-stack/switchyard/internal/config"
	"github.com/akshatdalakoti-stack/switchyard/internal/fees"
	"github.com/akshatdalakoti-stack/switchyard/internal/fraud"
	"github.com/akshatdalakoti-stack/switchyard/internal/gateway"
	"github.com/akshatdalakoti-stack/switchyard/internal/health"
	"github.com/akshatdalakoti-stack/switchyard/internal/idempotency"
	"github.com/akshatdalakoti-stack/switchyard/internal/ledger"
	"github.com/akshatdalakoti-stack/switchyard/internal/logger"
	"github.com/akshatdalakoti-stack/switchyard/internal/metrics"
	"github.com/akshatdalakoti-stack/switchyard/internal/middleware"
	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
	"github.com/akshatdalakoti-stack/switchyard/internal/payment/pgstore"
	"github.com/akshatdalakoti-stack/switchyard/internal/redisx"
	"github.com/akshatdalakoti-stack/switchyard/internal/routing"
	"github.com/akshatdalakoti-stack/switchyard/internal/testutil/testdb"
	"github.com/akshatdalakoti-stack/switchyard/internal/testutil/testinfra"
)

func TestMain(m *testing.M) {
	gin.SetMode(gin.TestMode)
	// Background paths (e.g. recovery) log via slog.Default; keep output clean.
	slog.SetDefault(logger.Discard())
	m.Run()
}

const testPassword = "end-to-end test password"

type env struct {
	t      *testing.T
	router http.Handler
	pool   *pgxpool.Pool
	store  *pgstore.Store
	// token holds a signed-in access token per role.
	token map[auth.Role]string
	// fastLock is the Redis idempotency lock (redis option only).
	fastLock idempotency.FastLocker
	// metrics is wired as in cmd/api, so tests can check what was counted.
	metrics *metrics.Metrics
}

type envOptions struct {
	gatewayLatency time.Duration
	// fraud enables screening. Off by default because many tests fire bursts
	// of payments from one customer, which the velocity rules would flag.
	fraud bool
	// router routes across gateways A/B/C (as cmd/api does) instead of the
	// single simulator.
	router bool
	// redis enables the Redis-backed login guard (3 failures), write rate
	// limit (writeLimit per minute) and idempotency fast path.
	redis      bool
	writeLimit int
}

func newEnv(t *testing.T) *env { return newEnvWith(t, envOptions{}) }

func newEnvWith(t *testing.T, o envOptions) *env {
	t.Helper()
	pool := testdb.New(t)
	ctx := context.Background()

	lat := o.gatewayLatency
	if lat == 0 {
		lat = 2 * time.Millisecond
	}
	sim, err := gateway.NewSimulator(gateway.Profile{Name: "gateway_sim", MinLatency: lat, MaxLatency: lat,
		Fees: fees.Schedule{BasisPoints: 200, Fixed: 10}})
	if err != nil {
		t.Fatal(err)
	}

	tokens, err := auth.NewTokens([]byte("e2e-secret-e2e-secret-e2e-secret-e2e"), "gopaycore", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	authSvc, err := auth.NewService(auth.NewPGStore(pool), tokens, bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}

	reg := health.NewRegistry(time.Second)
	reg.Register("postgres", pool.Ping)

	store := pgstore.New(pool)
	mx := metrics.New()
	var (
		processor   payment.Processor = sim
		gatewaysAPI api.GatewayRouter
		gwStats     api.GatewayStatsSource
	)
	if o.router {
		var routable []routing.Gateway
		for _, p := range []gateway.Profile{
			{Name: "gateway_a", MinLatency: time.Millisecond, MaxLatency: 3 * time.Millisecond, Fees: fees.Schedule{BasisPoints: 220, Fixed: 15}},
			{Name: "gateway_b", MinLatency: time.Millisecond, MaxLatency: 3 * time.Millisecond, Fees: fees.Schedule{BasisPoints: 160, Fixed: 10}},
			{Name: "gateway_c", MinLatency: time.Millisecond, MaxLatency: 3 * time.Millisecond, Fees: fees.Schedule{BasisPoints: 260, Fixed: 20}},
		} {
			g, err := gateway.NewSimulator(p)
			if err != nil {
				t.Fatal(err)
			}
			routable = append(routable, g)
		}
		cfg := routing.DefaultConfig()
		cfg.Exploration = 0 // deterministic routing in tests
		cfg.OnAttempt = mx.GatewayAttempt
		r, err := routing.New(cfg, routable, sim)
		if err != nil {
			t.Fatal(err)
		}
		processor, gatewaysAPI, gwStats = r, r, routing.NewStatsStore(pool)
	}
	opts := []payment.Option{payment.WithRefunds(store), payment.WithObserver(mx)}

	var (
		loginGuard   api.LoginGuard
		writeLimiter middleware.Allower
		fastLock     idempotency.FastLocker
	)
	if o.redis {
		rdb, prefix := testinfra.Redis(t)
		lim := redisx.NewLimiter(rdb, prefix)
		loginGuard = &redisx.LoginGuard{L: lim, MaxFailures: 3, Window: time.Minute}
		writeLimiter = lim
		fastLock = redisx.NewLocker(rdb, prefix)
	}
	var fraudSvc api.FraudService
	if o.fraud {
		fs := fraud.NewStore(pool)
		opts = append(opts, payment.WithFraudScreening(fraud.NewScreener(fs, fraud.NewEngine(fraud.DefaultConfig()))))
		fraudSvc = fs
	}
	cfg := config.Config{Env: config.EnvTest, Service: "gopaycore-e2e", HTTP: config.HTTPConfig{MaxBodyBytes: 1 << 20}}
	e := &env{
		fastLock: fastLock,
		metrics:  mx,
		t:        t,
		pool:     pool,
		store:    store,
		token:    map[auth.Role]string{},
		router: api.NewRouter(api.Deps{
			Config:       cfg,
			Logger:       logger.Discard(),
			Health:       reg,
			Started:      time.Now(),
			Payments:     payment.NewService(store, processor, time.Second, opts...),
			Gateways:     gatewaysAPI,
			GatewayStats: gwStats,
			Ledger:       ledger.NewStore(pool),
			Analytics:    analytics.NewStore(pool),
			Fraud:        fraudSvc,
			Auth:         authSvc,
			Tokens:       authSvc,
			Metrics:      mx.Middleware(api.PathEventStream),
			Idempotency: idempotency.Middleware(idempotency.Config{
				Store:     idempotency.NewPGStore(pool),
				Lease:     30 * time.Second,
				Retention: 24 * time.Hour,
				FastLock:  fastLock,
				Observe:   mx.IdempotencyOutcome,
			}),
			LoginGuard:       loginGuard,
			WriteLimiter:     writeLimiter,
			WriteLimitPerMin: o.writeLimit,
		}),
	}

	// One signed-in user per role, created and logged in through the API
	// itself, so sign-in is exercised by every test.
	if _, err := authSvc.Bootstrap(ctx, "admin@e2e.test", testPassword); err != nil {
		t.Fatal(err)
	}
	e.token[auth.RoleAdmin] = e.login("admin@e2e.test")
	for _, role := range []auth.Role{auth.RoleOperator, auth.RoleViewer} {
		email := strings.ToLower(string(role)) + "@e2e.test"
		body := `{"email":"` + email + `","password":"` + testPassword + `","role":"` + string(role) + `"}`
		if rec := e.request(http.MethodPost, "/api/v1/users", body, e.token[auth.RoleAdmin], nil); rec.Code != http.StatusCreated {
			t.Fatalf("create %s user: %d %s", role, rec.Code, rec.Body)
		}
		e.token[role] = e.login(email)
	}
	return e
}

func (e *env) login(email string) string {
	e.t.Helper()
	rec := e.request(http.MethodPost, "/api/v1/auth/login", `{"email":"`+email+`","password":"`+testPassword+`"}`, "", nil)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("login %s: %d %s", email, rec.Code, rec.Body)
	}
	return decode[api.LoginResponse](e.t, rec).AccessToken
}

// request sends a request with an optional bearer token and extra headers.
func (e *env) request(method, path, body, token string, headers map[string]string) *httptest.ResponseRecorder {
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

// do sends a request as the OPERATOR. POST /payments automatically gets a
// fresh Idempotency-Key, i.e. each call is a new logical payment.
func (e *env) do(method, path, body string) *httptest.ResponseRecorder {
	var headers map[string]string
	if method == http.MethodPost && path == "/api/v1/payments" {
		headers = map[string]string{idempotency.HeaderKey: uuid.NewString()}
	}
	return e.request(method, path, body, e.token[auth.RoleOperator], headers)
}

// pay sends POST /payments as the operator with an explicit idempotency key.
func (e *env) pay(key, body string) *httptest.ResponseRecorder {
	return e.request(http.MethodPost, "/api/v1/payments", body, e.token[auth.RoleOperator], map[string]string{idempotency.HeaderKey: key})
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %T: %v\nbody: %s", v, err, rec.Body)
	}
	return v
}
