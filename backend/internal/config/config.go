// Package config loads GoPayCore's runtime configuration from environment
// variables.
//
// Every setting has a safe development default so `go run ./cmd/api` works on a
// fresh checkout, but Load validates the result and refuses to start with
// values that would be dangerous or nonsensical (for example a zero shutdown
// timeout, or a production deployment without an explicit secret). Secrets are
// never given defaults outside the development environment.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// Environment names the deployment environment. It changes validation
// strictness and a few defaults (log format, Gin mode); it never changes
// business behaviour.
type Environment string

const (
	EnvDevelopment Environment = "development"
	EnvTest        Environment = "test"
	EnvProduction  Environment = "production"
)

// Config is the fully-resolved application configuration. It is built once at
// startup and passed explicitly to the components that need it; nothing reads
// environment variables after Load returns.
type Config struct {
	Env     Environment
	Service string

	HTTP        HTTPConfig
	Log         LogConfig
	Database    DatabaseConfig
	Payment     PaymentConfig
	Auth        AuthConfig
	Idempotency IdempotencyConfig
	Redis       RedisConfig
	Kafka       KafkaConfig
	Metrics     MetricsConfig
}

// MetricsConfig controls the Prometheus endpoint.
type MetricsConfig struct {
	// Addr is where GET /metrics is served: a separate listener, so the
	// metrics are reachable by Prometheus on the internal network without
	// being published next to the public API. Empty disables metrics
	// (METRICS_ADDR=off).
	Addr string
}

// RedisConfig controls the Redis-backed accelerators (rate limiting, login
// throttling, idempotency fast path). Optional in development.
type RedisConfig struct {
	URL                     string
	LoginMaxFailures        int
	LoginFailureWindow      time.Duration
	WriteRateLimitPerMinute int
}

// KafkaConfig controls event publishing and consumption. Without brokers,
// events still accumulate durably in the outbox table.
type KafkaConfig struct {
	Brokers      []string
	Topic        string
	Partitions   int
	PollInterval time.Duration
}

// AuthConfig controls authentication.
type AuthConfig struct {
	// JWTSecret signs access tokens (HS256). Required, at least 32 bytes.
	JWTSecret []byte
	JWTIssuer string
	TokenTTL  time.Duration
	// BootstrapEmail/BootstrapPassword create the first admin when the users
	// table is empty. Both or neither must be set.
	BootstrapEmail    string
	BootstrapPassword string
}

// IdempotencyConfig controls the idempotency engine.
type IdempotencyConfig struct {
	// Lease is how long one request may hold a key before a retry may take
	// over. Must exceed the slowest legitimate request.
	Lease time.Duration
	// Retention is how long completed responses stay replayable.
	Retention time.Duration
}

// DatabaseConfig controls the PostgreSQL connection pool.
type DatabaseConfig struct {
	// URL is a libpq-style connection string. It contains a password, so it is
	// required and has no default.
	URL string
	// MaxConns caps open connections. Payment requests hold a connection only
	// for the duration of a short transaction, never across a gateway call, so
	// a small pool serves many concurrent requests.
	MaxConns        int32
	MinConns        int32
	MaxConnLifetime time.Duration
	// MigrateOnStart applies pending migrations at boot.
	MigrateOnStart bool
}

// PaymentConfig controls the payment engine.
type PaymentConfig struct {
	// GatewayTimeout bounds a single charge call to a payment gateway.
	GatewayTimeout time.Duration
	// RecoveryAfter is how long a payment may sit in PENDING/PROCESSING
	// before the recovery worker resumes it.
	RecoveryAfter time.Duration
	// RecoveryInterval is how often the recovery worker runs.
	RecoveryInterval time.Duration
	// PlatformFeeBPS and PlatformFeeFixed are the platform's merchant
	// pricing (basis points of the amount plus a fixed fee in minor units).
	PlatformFeeBPS   int64
	PlatformFeeFixed int64
}

// HTTPConfig controls the public API listener.
type HTTPConfig struct {
	// Addr is the listen address, e.g. ":8080".
	Addr string
	// ReadHeaderTimeout bounds how long a client may take to send headers
	// (Slowloris protection).
	ReadHeaderTimeout time.Duration
	// ReadTimeout bounds reading the whole request, body included.
	ReadTimeout time.Duration
	// WriteTimeout bounds writing the response.
	WriteTimeout time.Duration
	// IdleTimeout bounds keep-alive connections between requests.
	IdleTimeout time.Duration
	// ShutdownTimeout is how long in-flight requests get to finish after a
	// SIGINT/SIGTERM before the server is closed forcibly.
	ShutdownTimeout time.Duration
	// MaxBodyBytes caps request body size. Payment requests are small; a hard
	// cap protects the JSON decoder from memory-exhaustion payloads.
	MaxBodyBytes int64
	// TrustedProxies lists the IPs or CIDRs of reverse proxies (nginx) whose
	// X-Forwarded-For header is believed. Empty (the default) trusts none,
	// so a client cannot spoof the IP that login throttling and fraud rules
	// see. Behind a proxy it must be set, or every client shares the
	// proxy's IP.
	TrustedProxies []string
}

// LogConfig controls structured logging.
type LogConfig struct {
	Level slog.Level
	// Format is "json" (machine-parseable, the default outside development)
	// or "text" (human-friendly, the default in development).
	Format string
}

// Load reads configuration from the process environment.
func Load() (Config, error) {
	return load(os.LookupEnv)
}

// lookupFunc matches os.LookupEnv so tests can supply a fake environment
// without mutating the real one (which would make parallel tests racy).
type lookupFunc func(key string) (string, bool)

func load(lookup lookupFunc) (Config, error) {
	r := reader{lookup: lookup}

	env := Environment(strings.ToLower(r.str("APP_ENV", string(EnvDevelopment))))

	defaultFormat := "json"
	if env == EnvDevelopment {
		defaultFormat = "text"
	}

	cfg := Config{
		Env:     env,
		Service: r.str("SERVICE_NAME", "gopaycore-api"),
		HTTP: HTTPConfig{
			Addr:              r.str("HTTP_ADDR", ":8080"),
			ReadHeaderTimeout: r.duration("HTTP_READ_HEADER_TIMEOUT", 5*time.Second),
			ReadTimeout:       r.duration("HTTP_READ_TIMEOUT", 15*time.Second),
			WriteTimeout:      r.duration("HTTP_WRITE_TIMEOUT", 30*time.Second),
			IdleTimeout:       r.duration("HTTP_IDLE_TIMEOUT", 60*time.Second),
			ShutdownTimeout:   r.duration("HTTP_SHUTDOWN_TIMEOUT", 20*time.Second),
			MaxBodyBytes:      r.int64("HTTP_MAX_BODY_BYTES", 1<<20), // 1 MiB
			TrustedProxies:    r.list("TRUSTED_PROXIES"),
		},
		Log: LogConfig{
			Level:  r.logLevel("LOG_LEVEL", slog.LevelInfo),
			Format: strings.ToLower(r.str("LOG_FORMAT", defaultFormat)),
		},
		Database: DatabaseConfig{
			URL:             r.str("DATABASE_URL", ""),
			MaxConns:        int32(r.int64("DB_MAX_CONNS", 20)),
			MinConns:        int32(r.int64("DB_MIN_CONNS", 2)),
			MaxConnLifetime: r.duration("DB_MAX_CONN_LIFETIME", 30*time.Minute),
			MigrateOnStart:  r.bool("DB_MIGRATE_ON_START", env != EnvProduction),
		},
		Payment: PaymentConfig{
			GatewayTimeout:   r.duration("PAYMENT_GATEWAY_TIMEOUT", 5*time.Second),
			RecoveryAfter:    r.duration("PAYMENT_RECOVERY_AFTER", 2*time.Minute),
			RecoveryInterval: r.duration("PAYMENT_RECOVERY_INTERVAL", 30*time.Second),
			PlatformFeeBPS:   r.int64("PLATFORM_FEE_BPS", 290),
			PlatformFeeFixed: r.int64("PLATFORM_FEE_FIXED", 30),
		},
		Auth: AuthConfig{
			JWTSecret:         []byte(r.str("JWT_SECRET", "")),
			JWTIssuer:         r.str("JWT_ISSUER", "gopaycore"),
			TokenTTL:          r.duration("JWT_TTL", time.Hour),
			BootstrapEmail:    r.str("BOOTSTRAP_ADMIN_EMAIL", ""),
			BootstrapPassword: r.str("BOOTSTRAP_ADMIN_PASSWORD", ""),
		},
		Redis: RedisConfig{
			URL:                     r.str("REDIS_URL", ""),
			LoginMaxFailures:        int(r.int64("LOGIN_MAX_FAILURES", 5)),
			LoginFailureWindow:      r.duration("LOGIN_FAILURE_WINDOW", 15*time.Minute),
			WriteRateLimitPerMinute: int(r.int64("WRITE_RATE_LIMIT_PER_MINUTE", 120)),
		},
		Kafka: KafkaConfig{
			Brokers:      r.list("KAFKA_BROKERS"),
			Topic:        r.str("KAFKA_TOPIC", "gopaycore.payment-events"),
			Partitions:   int(r.int64("KAFKA_PARTITIONS", 3)),
			PollInterval: r.duration("OUTBOX_POLL_INTERVAL", 500*time.Millisecond),
		},
		Idempotency: IdempotencyConfig{
			Lease:     r.duration("IDEMPOTENCY_LEASE", 30*time.Second),
			Retention: r.duration("IDEMPOTENCY_RETENTION", 24*time.Hour),
		},
		Metrics: MetricsConfig{Addr: r.str("METRICS_ADDR", ":9091")},
	}
	if strings.EqualFold(cfg.Metrics.Addr, "off") {
		cfg.Metrics.Addr = ""
	}

	if err := errors.Join(append(r.errs, cfg.validate()...)...); err != nil {
		return Config{}, fmt.Errorf("invalid configuration: %w", err)
	}
	return cfg, nil
}

// validate checks cross-field and range constraints. It returns every problem
// at once so an operator can fix a broken deployment in one pass.
func (c Config) validate() []error {
	var errs []error

	switch c.Env {
	case EnvDevelopment, EnvTest, EnvProduction:
	default:
		errs = append(errs, fmt.Errorf("APP_ENV must be one of development, test, production (got %q)", c.Env))
	}

	if strings.TrimSpace(c.Service) == "" {
		errs = append(errs, errors.New("SERVICE_NAME must not be empty"))
	}
	if strings.TrimSpace(c.HTTP.Addr) == "" {
		errs = append(errs, errors.New("HTTP_ADDR must not be empty"))
	}
	if c.Metrics.Addr != "" && c.Metrics.Addr == c.HTTP.Addr {
		errs = append(errs, errors.New("METRICS_ADDR must differ from HTTP_ADDR (metrics are served on their own listener)"))
	}
	for _, p := range c.HTTP.TrustedProxies {
		if _, _, err := net.ParseCIDR(p); err != nil && net.ParseIP(p) == nil {
			errs = append(errs, fmt.Errorf("TRUSTED_PROXIES: %q is not an IP address or CIDR", p))
		}
	}

	positive := map[string]time.Duration{
		"HTTP_READ_HEADER_TIMEOUT":  c.HTTP.ReadHeaderTimeout,
		"HTTP_READ_TIMEOUT":         c.HTTP.ReadTimeout,
		"HTTP_WRITE_TIMEOUT":        c.HTTP.WriteTimeout,
		"HTTP_IDLE_TIMEOUT":         c.HTTP.IdleTimeout,
		"HTTP_SHUTDOWN_TIMEOUT":     c.HTTP.ShutdownTimeout,
		"DB_MAX_CONN_LIFETIME":      c.Database.MaxConnLifetime,
		"PAYMENT_GATEWAY_TIMEOUT":   c.Payment.GatewayTimeout,
		"PAYMENT_RECOVERY_AFTER":    c.Payment.RecoveryAfter,
		"PAYMENT_RECOVERY_INTERVAL": c.Payment.RecoveryInterval,
		"JWT_TTL":                   c.Auth.TokenTTL,
		"IDEMPOTENCY_LEASE":         c.Idempotency.Lease,
		"IDEMPOTENCY_RETENTION":     c.Idempotency.Retention,
	}
	for name, d := range positive {
		if d <= 0 {
			errs = append(errs, fmt.Errorf("%s must be positive (got %s)", name, d))
		}
	}

	if c.HTTP.MaxBodyBytes < 1024 || c.HTTP.MaxBodyBytes > 10<<20 {
		errs = append(errs, fmt.Errorf("HTTP_MAX_BODY_BYTES must be between 1024 and %d (got %d)", 10<<20, c.HTTP.MaxBodyBytes))
	}

	if c.Log.Format != "json" && c.Log.Format != "text" {
		errs = append(errs, fmt.Errorf("LOG_FORMAT must be json or text (got %q)", c.Log.Format))
	}

	if c.Database.URL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required (see .env.example)"))
	} else if !strings.HasPrefix(c.Database.URL, "postgres://") && !strings.HasPrefix(c.Database.URL, "postgresql://") {
		// Deliberately do not echo the value: it contains a password.
		errs = append(errs, errors.New("DATABASE_URL must be a postgres:// URL"))
	}
	if c.Database.MaxConns < 1 || c.Database.MaxConns > 500 {
		errs = append(errs, fmt.Errorf("DB_MAX_CONNS must be between 1 and 500 (got %d)", c.Database.MaxConns))
	}
	if c.Database.MinConns < 0 || c.Database.MinConns > c.Database.MaxConns {
		errs = append(errs, fmt.Errorf("DB_MIN_CONNS must be between 0 and DB_MAX_CONNS (got %d)", c.Database.MinConns))
	}

	// A request can legitimately take gateway timeout + finalisation (5s).
	// The idempotency lease and the recovery threshold must both outlast it,
	// or a slow-but-healthy request could be taken over and run twice.
	inFlight := c.Payment.GatewayTimeout + 10*time.Second
	if c.Idempotency.Lease < inFlight {
		errs = append(errs, fmt.Errorf("IDEMPOTENCY_LEASE (%s) must be at least PAYMENT_GATEWAY_TIMEOUT + 10s (%s)", c.Idempotency.Lease, inFlight))
	}
	if c.Payment.RecoveryAfter < inFlight {
		errs = append(errs, fmt.Errorf("PAYMENT_RECOVERY_AFTER (%s) must be at least PAYMENT_GATEWAY_TIMEOUT + 10s (%s)", c.Payment.RecoveryAfter, inFlight))
	}
	if c.Payment.PlatformFeeBPS < 0 || c.Payment.PlatformFeeBPS > 10_000 {
		errs = append(errs, fmt.Errorf("PLATFORM_FEE_BPS must be between 0 and 10000 (got %d)", c.Payment.PlatformFeeBPS))
	}
	if c.Payment.PlatformFeeFixed < 0 {
		errs = append(errs, fmt.Errorf("PLATFORM_FEE_FIXED must not be negative (got %d)", c.Payment.PlatformFeeFixed))
	}
	if c.Idempotency.Retention < time.Hour {
		errs = append(errs, fmt.Errorf("IDEMPOTENCY_RETENTION must be at least 1h (got %s)", c.Idempotency.Retention))
	}

	if len(c.Auth.JWTSecret) == 0 {
		errs = append(errs, errors.New("JWT_SECRET is required (generate one with: openssl rand -hex 32)"))
	} else if len(c.Auth.JWTSecret) < 32 {
		errs = append(errs, errors.New("JWT_SECRET must be at least 32 bytes"))
	}
	if c.Auth.TokenTTL > 24*time.Hour {
		errs = append(errs, fmt.Errorf("JWT_TTL must be at most 24h (got %s)", c.Auth.TokenTTL))
	}
	if c.Env == EnvProduction && c.Redis.URL == "" {
		errs = append(errs, errors.New("REDIS_URL is required in production (login throttling and rate limits depend on it)"))
	}
	if c.Env == EnvProduction && len(c.Kafka.Brokers) == 0 {
		errs = append(errs, errors.New("KAFKA_BROKERS is required in production"))
	}
	if c.Redis.URL != "" && !strings.HasPrefix(c.Redis.URL, "redis://") && !strings.HasPrefix(c.Redis.URL, "rediss://") {
		errs = append(errs, errors.New("REDIS_URL must be a redis:// or rediss:// URL"))
	}
	if c.Redis.LoginMaxFailures < 1 || c.Redis.LoginFailureWindow <= 0 {
		errs = append(errs, errors.New("LOGIN_MAX_FAILURES must be >= 1 and LOGIN_FAILURE_WINDOW positive"))
	}
	if c.Redis.WriteRateLimitPerMinute < 0 {
		errs = append(errs, errors.New("WRITE_RATE_LIMIT_PER_MINUTE must not be negative (0 disables it)"))
	}
	if c.Kafka.Partitions < 1 || c.Kafka.Partitions > 64 {
		errs = append(errs, fmt.Errorf("KAFKA_PARTITIONS must be between 1 and 64 (got %d)", c.Kafka.Partitions))
	}
	if c.Kafka.PollInterval <= 0 {
		errs = append(errs, errors.New("OUTBOX_POLL_INTERVAL must be positive"))
	}
	if strings.TrimSpace(c.Kafka.Topic) == "" {
		errs = append(errs, errors.New("KAFKA_TOPIC must not be empty"))
	}

	if (c.Auth.BootstrapEmail == "") != (c.Auth.BootstrapPassword == "") {
		errs = append(errs, errors.New("BOOTSTRAP_ADMIN_EMAIL and BOOTSTRAP_ADMIN_PASSWORD must be set together"))
	}

	return errs
}

// IsProduction reports whether the service runs in the production environment.
func (c Config) IsProduction() bool { return c.Env == EnvProduction }

// reader wraps a lookup function and collects parse errors instead of failing
// on the first one.
type reader struct {
	lookup lookupFunc
	errs   []error
}

func (r *reader) raw(key string) (string, bool) {
	v, ok := r.lookup(key)
	if !ok {
		return "", false
	}
	v = strings.TrimSpace(v)
	return v, v != ""
}

func (r *reader) str(key, def string) string {
	if v, ok := r.raw(key); ok {
		return v
	}
	return def
}

func (r *reader) duration(key string, def time.Duration) time.Duration {
	v, ok := r.raw(key)
	if !ok {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("%s: %q is not a duration (use e.g. 5s, 250ms)", key, v))
		return def
	}
	return d
}

func (r *reader) int64(key string, def int64) int64 {
	v, ok := r.raw(key)
	if !ok {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("%s: %q is not an integer", key, v))
		return def
	}
	return n
}

// list parses a comma-separated value, dropping empty items.
func (r *reader) list(key string) []string {
	v, ok := r.raw(key)
	if !ok {
		return nil
	}
	var out []string
	for _, item := range strings.Split(v, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func (r *reader) bool(key string, def bool) bool {
	v, ok := r.raw(key)
	if !ok {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("%s: %q is not a boolean (true/false)", key, v))
		return def
	}
	return b
}

func (r *reader) logLevel(key string, def slog.Level) slog.Level {
	v, ok := r.raw(key)
	if !ok {
		return def
	}
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(v)); err != nil {
		r.errs = append(r.errs, fmt.Errorf("%s: %q is not a log level (debug, info, warn, error)", key, v))
		return def
	}
	return lvl
}
