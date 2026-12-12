// Package testinfra gives integration tests isolated Redis and Kafka
// resources: a random Redis key prefix and a fresh Kafka topic per test.
//
// Addresses come from TEST_REDIS_URL / TEST_KAFKA_BROKERS, or the repository
// .env. Tests are skipped when they are not configured, unless
// GOPAYCORE_REQUIRE_DB=1 (set in CI), in which case they fail.
package testinfra

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joho/godotenv"
	"github.com/redis/go-redis/v9"

	"github.com/akshatdalakoti-stack/switchyard/internal/events"
	"github.com/akshatdalakoti-stack/switchyard/internal/redisx"
)

func setting(name string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		if env, err := godotenv.Read(filepath.Join(dir, ".env")); err == nil {
			return env[name]
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func unavailable(t testing.TB, msg string) {
	t.Helper()
	if os.Getenv("GOPAYCORE_REQUIRE_DB") == "1" {
		t.Fatal(msg)
	}
	t.Skip(msg)
}

// RandomID returns a short random hex string.
func RandomID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Redis returns a client and a unique key prefix; keys under the prefix are
// deleted when the test ends.
func Redis(t testing.TB) (*redis.Client, string) {
	t.Helper()
	url := setting("TEST_REDIS_URL")
	if url == "" {
		unavailable(t, "TEST_REDIS_URL not set; start Redis with `docker compose up -d redis`")
	}
	c, err := redisx.Connect(context.Background(), url)
	if err != nil {
		unavailable(t, "redis not reachable: "+err.Error())
	}
	prefix := "test:" + RandomID() + ":"
	t.Cleanup(func() {
		ctx := context.Background()
		var cursor uint64
		for {
			keys, next, err := c.Scan(ctx, cursor, prefix+"*", 200).Result()
			if err != nil {
				break
			}
			if len(keys) > 0 {
				c.Del(ctx, keys...)
			}
			if cursor = next; cursor == 0 {
				break
			}
		}
		_ = c.Close()
	})
	return c, prefix
}

// Kafka returns the brokers and a freshly created topic for this test.
func Kafka(t testing.TB, partitions int) (brokers []string, topic string) {
	t.Helper()
	raw := setting("TEST_KAFKA_BROKERS")
	if raw == "" {
		unavailable(t, "TEST_KAFKA_BROKERS not set; start Kafka with `docker compose up -d kafka`")
	}
	for _, b := range strings.Split(raw, ",") {
		if b = strings.TrimSpace(b); b != "" {
			brokers = append(brokers, b)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := events.PingKafka(ctx, brokers); err != nil {
		unavailable(t, "kafka not reachable: "+err.Error())
	}
	topic = "test." + RandomID()
	if err := events.EnsureTopic(ctx, brokers, topic, partitions); err != nil {
		t.Fatalf("create topic: %v", err)
	}
	return brokers, topic
}
