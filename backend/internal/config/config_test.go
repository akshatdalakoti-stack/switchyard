package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

// fakeEnv builds a lookup function over a fixed map, so tests never touch the
// real process environment and can run in parallel.
//
// DATABASE_URL and JWT_SECRET are always present unless a test overrides
// them, because they are the required settings.
func fakeEnv(vars map[string]string) lookupFunc {
	return func(key string) (string, bool) {
		if v, ok := vars[key]; ok {
			return v, true
		}
		if key == "DATABASE_URL" {
			return testDSN, true
		}
		if key == "JWT_SECRET" {
			return "0123456789abcdef0123456789abcdef", true
		}
		// Required in production since Phase 7.
		if key == "REDIS_URL" {
			return "redis://localhost:6380/0", true
		}
		if key == "KAFKA_BROKERS" {
			return "localhost:9094", true
		}
		return "", false
	}
}

const testDSN = "postgres://u:p@localhost:5434/db?sslmode=disable"

func TestLoadDefaults(t *testing.T) {
	t.Parallel()

	cfg, err := load(fakeEnv(nil))
	if err != nil {
		t.Fatalf("load with empty env: %v", err)
	}

	if cfg.Env != EnvDevelopment {
		t.Errorf("Env = %q, want development", cfg.Env)
	}
	if cfg.HTTP.Addr != ":8080" {
		t.Errorf("HTTP.Addr = %q, want :8080", cfg.HTTP.Addr)
	}
	if cfg.HTTP.ShutdownTimeout != 20*time.Second {
		t.Errorf("ShutdownTimeout = %s, want 20s", cfg.HTTP.ShutdownTimeout)
	}
	if cfg.Log.Format != "text" {
		t.Errorf("development log format = %q, want text", cfg.Log.Format)
	}
	if cfg.Log.Level != slog.LevelInfo {
		t.Errorf("Log.Level = %v, want info", cfg.Log.Level)
	}
}

func TestLoadOverrides(t *testing.T) {
	t.Parallel()

	cfg, err := load(fakeEnv(map[string]string{
		"APP_ENV":               "Production", // case-insensitive
		"HTTP_ADDR":             ":9000",
		"HTTP_SHUTDOWN_TIMEOUT": "3s",
		"HTTP_MAX_BODY_BYTES":   "4096",
		"LOG_LEVEL":             "debug",
	}))
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if !cfg.IsProduction() {
		t.Errorf("IsProduction() = false, want true")
	}
	if cfg.Log.Format != "json" {
		t.Errorf("production log format = %q, want json", cfg.Log.Format)
	}
	if cfg.HTTP.Addr != ":9000" || cfg.HTTP.ShutdownTimeout != 3*time.Second || cfg.HTTP.MaxBodyBytes != 4096 {
		t.Errorf("overrides not applied: %+v", cfg.HTTP)
	}
	if cfg.Log.Level != slog.LevelDebug {
		t.Errorf("Log.Level = %v, want debug", cfg.Log.Level)
	}
}

func TestLoadBlankValueFallsBackToDefault(t *testing.T) {
	t.Parallel()

	cfg, err := load(fakeEnv(map[string]string{"HTTP_ADDR": "   "}))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.HTTP.Addr != ":8080" {
		t.Errorf("blank HTTP_ADDR should fall back to default, got %q", cfg.HTTP.Addr)
	}
}

func TestLoadReportsAllErrors(t *testing.T) {
	t.Parallel()

	_, err := load(fakeEnv(map[string]string{
		"APP_ENV":               "staging",
		"HTTP_SHUTDOWN_TIMEOUT": "soon",
		"HTTP_READ_TIMEOUT":     "-1s",
		"HTTP_MAX_BODY_BYTES":   "12",
		"LOG_LEVEL":             "loud",
		"LOG_FORMAT":            "xml",
	}))
	if err == nil {
		t.Fatal("expected an error for invalid configuration")
	}

	msg := err.Error()
	for _, want := range []string{
		"APP_ENV",
		"HTTP_SHUTDOWN_TIMEOUT",
		"HTTP_READ_TIMEOUT",
		"HTTP_MAX_BODY_BYTES",
		"LOG_LEVEL",
		"LOG_FORMAT",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error should mention %s; got:\n%s", want, msg)
		}
	}
}

func TestDatabaseURLIsRequired(t *testing.T) {
	t.Parallel()

	_, err := load(fakeEnv(map[string]string{"DATABASE_URL": ""}))
	if err == nil || !strings.Contains(err.Error(), "DATABASE_URL is required") {
		t.Fatalf("expected missing DATABASE_URL error, got %v", err)
	}
}

func TestDatabaseURLIsNotEchoedInErrors(t *testing.T) {
	t.Parallel()

	const secret = "mysql://root:hunter2@db/prod"
	_, err := load(fakeEnv(map[string]string{"DATABASE_URL": secret}))
	if err == nil {
		t.Fatal("expected an error for a non-postgres URL")
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("error message leaks the database password: %v", err)
	}
}

func TestDatabaseDefaultsAndPoolBounds(t *testing.T) {
	t.Parallel()

	cfg, err := load(fakeEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Database.MigrateOnStart {
		t.Error("migrations should run on start by default in development")
	}
	if cfg.Payment.GatewayTimeout != 5*time.Second {
		t.Errorf("GatewayTimeout = %s, want 5s", cfg.Payment.GatewayTimeout)
	}

	prod, err := load(fakeEnv(map[string]string{"APP_ENV": "production"}))
	if err != nil {
		t.Fatal(err)
	}
	if prod.Database.MigrateOnStart {
		t.Error("production must not auto-migrate unless explicitly enabled")
	}

	_, err = load(fakeEnv(map[string]string{"DB_MAX_CONNS": "4", "DB_MIN_CONNS": "8"}))
	if err == nil || !strings.Contains(err.Error(), "DB_MIN_CONNS") {
		t.Errorf("min > max conns should be rejected, got %v", err)
	}
}

func TestAuthAndIdempotencyValidation(t *testing.T) {
	t.Parallel()

	_, err := load(fakeEnv(map[string]string{
		"JWT_SECRET":              "too-short",
		"BOOTSTRAP_ADMIN_EMAIL":   "admin@example.com",
		"PAYMENT_GATEWAY_TIMEOUT": "30s",
		"IDEMPOTENCY_LEASE":       "10s",
		"PAYMENT_RECOVERY_AFTER":  "20s",
	}))
	if err == nil {
		t.Fatal("expected validation errors")
	}
	for _, want := range []string{"JWT_SECRET must be at least 32 bytes", "must be set together", "IDEMPOTENCY_LEASE", "PAYMENT_RECOVERY_AFTER"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %q; got:\n%v", want, err)
		}
	}

	if _, err := load(fakeEnv(map[string]string{"JWT_SECRET": ""})); err == nil || !strings.Contains(err.Error(), "JWT_SECRET is required") {
		t.Errorf("missing JWT_SECRET should be rejected, got %v", err)
	}
}

func TestRedisAndKafkaSettings(t *testing.T) {
	t.Parallel()

	cfg, err := load(fakeEnv(map[string]string{"KAFKA_BROKERS": " broker1:9092, ,broker2:9092 "}))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Kafka.Brokers) != 2 || cfg.Kafka.Brokers[1] != "broker2:9092" || cfg.Kafka.Partitions != 3 {
		t.Fatalf("kafka config = %+v", cfg.Kafka)
	}

	_, err = load(fakeEnv(map[string]string{"APP_ENV": "production", "REDIS_URL": "", "KAFKA_BROKERS": ""}))
	if err == nil || !strings.Contains(err.Error(), "REDIS_URL is required") || !strings.Contains(err.Error(), "KAFKA_BROKERS is required") {
		t.Fatalf("production without Redis/Kafka should be rejected, got %v", err)
	}
	if _, err := load(fakeEnv(map[string]string{"REDIS_URL": "", "KAFKA_BROKERS": ""})); err != nil {
		t.Fatalf("development may run without Redis/Kafka: %v", err)
	}
	if _, err := load(fakeEnv(map[string]string{"KAFKA_PARTITIONS": "0", "REDIS_URL": "http://nope"})); err == nil {
		t.Fatal("invalid partitions and Redis URL accepted")
	}
}

func TestMetricsAndTrustedProxies(t *testing.T) {
	t.Parallel()

	cfg, err := load(fakeEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Metrics.Addr != ":9091" || len(cfg.HTTP.TrustedProxies) != 0 {
		t.Fatalf("defaults: metrics %q, trusted proxies %v (want :9091 and none)", cfg.Metrics.Addr, cfg.HTTP.TrustedProxies)
	}

	cfg, err = load(fakeEnv(map[string]string{"METRICS_ADDR": "OFF", "TRUSTED_PROXIES": "172.30.57.0/24, 10.0.0.7"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Metrics.Addr != "" || len(cfg.HTTP.TrustedProxies) != 2 {
		t.Fatalf("overrides: metrics %q, trusted proxies %v", cfg.Metrics.Addr, cfg.HTTP.TrustedProxies)
	}

	_, err = load(fakeEnv(map[string]string{"TRUSTED_PROXIES": "nginx", "HTTP_ADDR": ":9091"}))
	if err == nil || !strings.Contains(err.Error(), `"nginx" is not an IP`) || !strings.Contains(err.Error(), "METRICS_ADDR must differ") {
		t.Fatalf("bad proxy and clashing listener should both be reported, got %v", err)
	}
}
