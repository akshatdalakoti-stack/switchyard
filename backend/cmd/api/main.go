// Command api runs the GoPayCore HTTP API.
//
// main only wires components together: load config, build the logger, connect
// to the database, build the services, start the server and background
// workers, and wait for a stop signal. All behaviour lives in internal
// packages where it can be tested.
//
//	@title						GoPayCore API
//	@version					1.0.0
//	@description				Distributed payment processing and fraud detection platform (simulation: no real money, no real card data).
//	@description				All amounts are integers in minor units (2599 = 25.99 USD). Errors use a single envelope with a stable machine-readable code.
//	@description				Sign in at POST /api/v1/auth/login, then click Authorize and enter "Bearer <access_token>".
//	@BasePath					/
//	@schemes					http
//	@securityDefinitions.apikey	BearerAuth
//	@in							header
//	@name						Authorization
//	@description				"Bearer " followed by the access token from /api/v1/auth/login
//	@tag.name					auth
//	@tag.description			Sign-in and user management
//	@tag.name					payments
//	@tag.description			Create, process, refund and query payments
//	@tag.name					gateways
//	@tag.description			Intelligent routing, circuit breakers and fault injection
//	@tag.name					analytics
//	@tag.description			Dashboard figures
//	@tag.name					events
//	@tag.description			Live event stream (Kafka consumer)
//	@tag.name					fraud
//	@tag.description			Risk scoring and fraud alerts
//	@tag.name					ledger
//	@tag.description			Double-entry ledger, balances and reconciliation
//	@tag.name					system
//	@tag.description			Health and readiness
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	swaggerFiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"

	"github.com/akshatdalakoti-stack/switchyard/internal/analytics"
	"github.com/akshatdalakoti-stack/switchyard/internal/api"
	_ "github.com/akshatdalakoti-stack/switchyard/internal/apidocs" // registers the generated OpenAPI spec
	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
	"github.com/akshatdalakoti-stack/switchyard/internal/buildinfo"
	"github.com/akshatdalakoti-stack/switchyard/internal/config"
	"github.com/akshatdalakoti-stack/switchyard/internal/database"
	"github.com/akshatdalakoti-stack/switchyard/internal/events"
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
	"github.com/akshatdalakoti-stack/switchyard/internal/server"
	"github.com/akshatdalakoti-stack/switchyard/migrations"
)

func main() {
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "serve":
		err = run()
	case "migrate":
		err = migrateOnly()
	case "healthcheck":
		err = healthcheck()
	default:
		err = fmt.Errorf("unknown command %q (use serve, migrate or healthcheck)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gopaycore:", err)
		os.Exit(1)
	}
}

// migrateOnly applies pending migrations and exits: the deploy step for
// production, where DB_MIGRATE_ON_START defaults to false so that several
// API instances never race to change the schema while serving traffic.
func migrateOnly() error {
	loadDotEnv()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := logger.New(os.Stdout, cfg)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	pool, err := database.Connect(ctx, cfg.Database, nil)
	if err != nil {
		return err
	}
	defer pool.Close()
	n, err := database.Migrate(ctx, pool, migrations.FS, log)
	if err != nil {
		return err
	}
	log.Info("database schema up to date", slog.Int("applied", n))
	return nil
}

// healthcheck probes this container's own liveness endpoint. The runtime
// image has no shell or curl, so the binary checks itself (Docker
// HEALTHCHECK). It reads only HTTP_ADDR, so it works without the secrets
// the server needs.
func healthcheck() error {
	addr := os.Getenv("HTTP_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("HTTP_ADDR %q: %w", addr, err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	res, err := client.Get("http://" + net.JoinHostPort(host, port) + api.PathHealthLive)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("liveness probe answered %d", res.StatusCode)
	}
	return nil
}

func run() error {
	loadDotEnv()

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	log := logger.New(os.Stdout, cfg)
	slog.SetDefault(log)

	if cfg.Env == config.EnvDevelopment {
		gin.SetMode(gin.DebugMode)
	} else {
		gin.SetMode(gin.ReleaseMode)
	}

	b := buildinfo.Get()
	log.Info("starting gopaycore",
		slog.String("version", b.Version),
		slog.String("commit", b.Commit),
		slog.String("go", b.GoVersion),
	)

	// SIGINT for Ctrl-C locally, SIGTERM for `docker stop` / Kubernetes.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := database.Connect(ctx, cfg.Database, nil)
	if err != nil {
		return err
	}
	// Closed after the HTTP server has drained and the workers have stopped
	// (see AfterShutdown); this defer only covers early-return paths.
	poolClosed := false
	defer func() {
		if !poolClosed {
			pool.Close()
		}
	}()

	if cfg.Database.MigrateOnStart {
		n, err := database.Migrate(ctx, pool, migrations.FS, log)
		if err != nil {
			return err
		}
		log.Info("database schema up to date", slog.Int("applied", n))
	}

	// --- Auth -------------------------------------------------------------
	tokens, err := auth.NewTokens(cfg.Auth.JWTSecret, cfg.Auth.JWTIssuer, cfg.Auth.TokenTTL)
	if err != nil {
		return err
	}
	authSvc, err := auth.NewService(auth.NewPGStore(pool), tokens, auth.DefaultBcryptCost)
	if err != nil {
		return err
	}
	if cfg.Auth.BootstrapEmail != "" {
		created, err := authSvc.Bootstrap(ctx, cfg.Auth.BootstrapEmail, cfg.Auth.BootstrapPassword)
		if err != nil {
			return err
		}
		if created {
			log.Info("bootstrap admin created", slog.String("email", cfg.Auth.BootstrapEmail))
		}
	}

	// Collectors are always created (they cost nothing unscraped); the
	// endpoint is served only when METRICS_ADDR is set.
	mx := metrics.New()

	// --- Payments ---------------------------------------------------------
	gatewayRouter, err := newGatewayRouter(mx.GatewayAttempt)
	if err != nil {
		return err
	}
	mx.WatchGateways(func() []metrics.GatewayState {
		var out []metrics.GatewayState
		for _, g := range gatewayRouter.Status(10_000) {
			out = append(out, metrics.GatewayState{
				Name: g.Name, Routable: g.Routable, Breaker: string(g.Breaker.State),
				Score: g.Live.Score, SuccessRate: g.Live.SuccessRate, LatencyMS: g.Live.LatencyMS,
			})
		}
		return out
	})
	pricing := fees.Schedule{BasisPoints: cfg.Payment.PlatformFeeBPS, Fixed: cfg.Payment.PlatformFeeFixed}
	paymentStore := pgstore.New(pool)
	fraudStore := fraud.NewStore(pool)
	payments := payment.NewService(paymentStore, gatewayRouter, cfg.Payment.GatewayTimeout,
		payment.WithRefunds(paymentStore),
		payment.WithPricing(pricing),
		payment.WithFraudScreening(fraud.NewScreener(fraudStore, fraud.NewEngine(fraud.DefaultConfig()))),
		payment.WithObserver(mx),
	)

	checks := health.NewRegistry(2 * time.Second)
	checks.Register("postgres", pool.Ping)

	// --- Redis (accelerators; PostgreSQL stays the source of truth) -------
	var (
		loginGuard   api.LoginGuard
		writeLimiter middleware.Allower
		fastLock     idempotency.FastLocker
		closers      []func() error
	)
	if cfg.Redis.URL != "" {
		rdb, err := redisx.Connect(ctx, cfg.Redis.URL)
		if err != nil {
			return err
		}
		closers = append(closers, rdb.Close)
		checks.Register("redis", func(ctx context.Context) error { return rdb.Ping(ctx).Err() })
		limiter := redisx.NewLimiter(rdb, "gopaycore:")
		loginGuard = &redisx.LoginGuard{L: limiter, MaxFailures: cfg.Redis.LoginMaxFailures, Window: cfg.Redis.LoginFailureWindow}
		writeLimiter = limiter
		fastLock = redisx.NewLocker(rdb, "gopaycore:")
	} else {
		log.Warn("REDIS_URL not set: login throttling, rate limits and the idempotency fast path are disabled")
	}

	idemStore := idempotency.NewPGStore(pool)
	idem := idempotency.Middleware(idempotency.Config{
		Store:     idemStore,
		Lease:     cfg.Idempotency.Lease,
		Retention: cfg.Idempotency.Retention,
		FastLock:  fastLock,
		Observe:   mx.IdempotencyOutcome,
	})

	// --- Background workers ----------------------------------------------
	// They stop when ctx is cancelled (shutdown signal) and are waited for
	// before the pool closes.
	var workers sync.WaitGroup

	// --- Kafka: outbox relay and consumers ---------------------------------
	var hub *events.Hub
	if len(cfg.Kafka.Brokers) > 0 {
		hub, err = startEventPipeline(ctx, cfg.Kafka, pool, log, mx, &workers, &closers)
		if err != nil {
			return err
		}
		checks.Register("kafka", func(ctx context.Context) error { return events.PingKafka(ctx, cfg.Kafka.Brokers) })
		checks.Register("outbox", func(ctx context.Context) error {
			n, oldest, err := events.Lag(ctx, pool)
			if err != nil {
				return err
			}
			if oldest > 2*time.Minute {
				return fmt.Errorf("relay stalled: %d events pending, oldest %s", n, oldest.Round(time.Second))
			}
			return nil
		})
	} else {
		log.Warn("KAFKA_BROKERS not set: events are written to the outbox but not published")
	}
	mx.WatchOutbox(func(ctx context.Context) (int64, time.Duration, error) { return events.Lag(ctx, pool) })
	workers.Go(func() {
		(&payment.Recoverer{
			Service:    payments,
			Store:      paymentStore,
			Refunds:    paymentStore,
			StuckAfter: cfg.Payment.RecoveryAfter,
			Interval:   cfg.Payment.RecoveryInterval,
			BatchSize:  50,
			Logger:     log.With(slog.String("worker", "payment_recovery")),
		}).Run(ctx)
	})
	workers.Go(func() {
		idempotency.RunJanitor(ctx, idemStore, 10*time.Minute, log.With(slog.String("worker", "idempotency_janitor")))
	})

	// --- HTTP -------------------------------------------------------------
	deps := api.Deps{
		Config:       cfg,
		Logger:       log,
		Health:       checks,
		Started:      time.Now(),
		Payments:     payments,
		Ledger:       ledger.NewStore(pool),
		Analytics:    analytics.NewStore(pool),
		Fraud:        fraudStore,
		Gateways:     gatewayRouter,
		GatewayStats: routing.NewStatsStore(pool),
		Auth:         authSvc,
		Tokens:       authSvc,
		Idempotency:  idem,
		Docs:         ginSwagger.WrapHandler(swaggerFiles.Handler),
		Metrics:      mx.Middleware(api.PathEventStream),

		LoginGuard:       loginGuard,
		WriteLimiter:     writeLimiter,
		WriteLimitPerMin: cfg.Redis.WriteRateLimitPerMinute,
	}
	if hub != nil {
		deps.Events = hub
	}
	router := api.NewRouter(deps)

	// Listen before serving so that "address already in use" is reported
	// synchronously as a startup error rather than from a goroutine.
	ln, err := net.Listen("tcp", cfg.HTTP.Addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.HTTP.Addr, err)
	}

	// Metrics get their own listener so /metrics is reachable by Prometheus
	// on the internal network without being published with the API.
	var metricsSrv *http.Server
	if cfg.Metrics.Addr != "" {
		mln, err := net.Listen("tcp", cfg.Metrics.Addr)
		if err != nil {
			_ = ln.Close()
			return fmt.Errorf("listen on %s (METRICS_ADDR): %w", cfg.Metrics.Addr, err)
		}
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", mx.Handler())
		metricsSrv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() {
			if err := metricsSrv.Serve(mln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("metrics server stopped", slog.Any("error", err))
			}
		}()
		log.Info("metrics listening", slog.String("addr", mln.Addr().String()))
	}

	srv := &http.Server{
		Handler:           router,
		ReadHeaderTimeout: cfg.HTTP.ReadHeaderTimeout,
		ReadTimeout:       cfg.HTTP.ReadTimeout,
		WriteTimeout:      cfg.HTTP.WriteTimeout,
		IdleTimeout:       cfg.HTTP.IdleTimeout,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}

	return server.Serve(ctx, ln, srv, server.Options{
		ShutdownTimeout: cfg.HTTP.ShutdownTimeout,
		Logger:          log,
		// Draining first (readiness fails, so the proxy stops sending new
		// work), then end live streams, which Shutdown would otherwise wait
		// on until its timeout.
		BeforeShutdown: []func(){checks.SetDraining, func() {
			if hub != nil {
				hub.Close()
			}
		}},
		AfterShutdown: []func(context.Context) error{
			func(ctx context.Context) error {
				if metricsSrv != nil {
					_ = metricsSrv.Shutdown(ctx)
				}
				workers.Wait()
				for _, c := range closers {
					_ = c()
				}
				// Only now is nothing using the pool.
				pool.Close()
				poolClosed = true
				return nil
			},
		},
	})
}

// startEventPipeline creates the Kafka topics and starts the outbox relay and
// the event-log consumer (which also feeds the live stream hub).
func startEventPipeline(ctx context.Context, cfg config.KafkaConfig, pool *pgxpool.Pool, log *slog.Logger,
	mx *metrics.Metrics, workers *sync.WaitGroup, closers *[]func() error) (*events.Hub, error) {
	dlqTopic := cfg.Topic + ".dlq"
	for _, t := range []struct {
		name       string
		partitions int
	}{{cfg.Topic, cfg.Partitions}, {dlqTopic, 1}} {
		if err := events.EnsureTopic(ctx, cfg.Brokers, t.name, t.partitions); err != nil {
			return nil, err
		}
	}

	pub := events.NewKafkaPublisher(cfg.Brokers, cfg.Topic)
	dlq := events.NewKafkaPublisher(cfg.Brokers, dlqTopic)
	*closers = append(*closers, pub.Close, dlq.Close)

	relayCfg := events.DefaultRelayConfig()
	relayCfg.PollInterval = cfg.PollInterval
	relayCfg.OnPublished = mx.OutboxPublished
	relayCfg.OnPublishError = mx.OutboxPublishError
	relay := events.NewRelay(pool, pub, relayCfg, log.With(slog.String("worker", "outbox_relay")))
	workers.Go(func() { relay.Run(ctx) })

	hub := events.NewHub()
	consumer := events.NewConsumer(
		events.NewKafkaSource(cfg.Brokers, cfg.Topic, "gopaycore-event-log"),
		&events.EventLogHandler{DB: pool, OnStored: hub.Broadcast},
		dlq, log.With(slog.String("worker", "event_log_consumer")))
	workers.Go(func() { consumer.Run(ctx) })
	mx.WatchConsumer(consumer.Stats)
	mx.WatchStream(hub.Subscribers, hub.Dropped)

	log.Info("event pipeline started", slog.String("topic", cfg.Topic), slog.Int("partitions", cfg.Partitions))
	return hub, nil
}

// newGatewayRouter builds the three simulated gateways and the router that
// chooses between them. Each has a different trade-off, so routing decisions
// are visible in the data:
//
//	gateway_a  fast, mid-priced         2.2% + 15, 40-120ms, 1% errors
//	gateway_b  cheapest, slow, flaky    1.6% + 10, 150-400ms, 4% errors
//	gateway_c  most reliable, priciest  2.6% + 20, 60-150ms, 0.2% errors
//
// gateway_sim (the single simulator used before Phase 6) stays registered
// as a non-routable gateway so payments it captured can still be refunded.
func newGatewayRouter(onAttempt func(payment.Attempt)) (*routing.Router, error) {
	profiles := []gateway.Profile{
		{Name: "gateway_a", MinLatency: 40 * time.Millisecond, MaxLatency: 120 * time.Millisecond, FailureRate: 0.01,
			Fees: fees.Schedule{BasisPoints: 220, Fixed: 15}},
		{Name: "gateway_b", MinLatency: 150 * time.Millisecond, MaxLatency: 400 * time.Millisecond, FailureRate: 0.04,
			Fees: fees.Schedule{BasisPoints: 160, Fixed: 10}},
		{Name: "gateway_c", MinLatency: 60 * time.Millisecond, MaxLatency: 150 * time.Millisecond, FailureRate: 0.002,
			Fees: fees.Schedule{BasisPoints: 260, Fixed: 20}},
	}
	var routable []routing.Gateway
	for _, p := range profiles {
		g, err := gateway.NewSimulator(p)
		if err != nil {
			return nil, err
		}
		routable = append(routable, g)
	}
	legacy, err := gateway.NewSimulator(gateway.Profile{Name: "gateway_sim", MinLatency: 40 * time.Millisecond,
		MaxLatency: 180 * time.Millisecond, Fees: fees.Schedule{BasisPoints: 200, Fixed: 10}})
	if err != nil {
		return nil, err
	}
	cfg := routing.DefaultConfig()
	cfg.OnAttempt = onAttempt
	return routing.New(cfg, routable, legacy)
}

// loadDotEnv loads .env from the working directory or its parent (the repo
// root when running from backend/). Variables already set in the real
// environment always win, so this never overrides deployment config.
func loadDotEnv() {
	for _, path := range []string{".env", "../.env"} {
		if err := godotenv.Load(path); err == nil || !errors.Is(err, fs.ErrNotExist) {
			return
		}
	}
}
