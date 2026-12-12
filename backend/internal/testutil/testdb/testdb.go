// Package testdb gives integration tests an isolated, fully migrated
// PostgreSQL schema.
//
// Each call to New creates a uniquely named schema in the test database,
// points a fresh pool's search_path at it, applies all migrations, and drops
// the schema when the test ends. Tests (and test packages, which `go test`
// runs in parallel) therefore never see each other's rows.
//
// The database URL comes from TEST_DATABASE_URL, or from the repository's .env
// file if the variable is not exported. If neither is set the test is skipped,
// unless GOPAYCORE_REQUIRE_DB=1, in which case it fails (use that in CI so a
// misconfigured pipeline cannot silently skip the integration suite).
package testdb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"

	"github.com/akshatdalakoti-stack/switchyard/internal/config"
	"github.com/akshatdalakoti-stack/switchyard/internal/database"
	"github.com/akshatdalakoti-stack/switchyard/internal/logger"
	"github.com/akshatdalakoti-stack/switchyard/migrations"
)

// URL returns the test database URL, or "" if none is configured.
func URL() string {
	if u := os.Getenv("TEST_DATABASE_URL"); u != "" {
		return u
	}
	// Walk up from the package directory to find the repo-root .env.
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		if env, err := godotenv.Read(filepath.Join(dir, ".env")); err == nil {
			return env["TEST_DATABASE_URL"]
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// New returns a pool bound to a fresh, migrated schema.
func New(t testing.TB) *pgxpool.Pool {
	t.Helper()
	pool, _ := NewWithSchema(t, true)
	return pool
}

// NewWithSchema is New with control over migration; it also returns the
// schema name. Migration tests use migrate=false to start from an empty
// schema.
func NewWithSchema(t testing.TB, migrate bool) (*pgxpool.Pool, string) {
	t.Helper()

	url := URL()
	if url == "" {
		msg := "TEST_DATABASE_URL not set; start Postgres with `docker compose up -d postgres` (see .env.example)"
		if os.Getenv("GOPAYCORE_REQUIRE_DB") == "1" {
			t.Fatal(msg)
		}
		t.Skip(msg)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	admin, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatalf("testdb: connect: %v", err)
	}

	var b [6]byte
	_, _ = rand.Read(b[:])
	schema := "t_" + hex.EncodeToString(b[:])
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("testdb: create schema: %v", err)
	}

	pool, err := database.Connect(ctx, config.DatabaseConfig{
		URL:             url,
		MaxConns:        20,
		MinConns:        0,
		MaxConnLifetime: time.Minute,
	}, map[string]string{"search_path": schema})
	if err != nil {
		t.Fatalf("testdb: %v", err)
	}

	t.Cleanup(func() {
		pool.Close()
		cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer ccancel()
		if _, err := admin.Exec(cctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("testdb: drop schema %s: %v", schema, err)
		}
		_ = admin.Close(cctx)
	})

	if migrate {
		if _, err := database.Migrate(ctx, pool, migrations.FS, logger.Discard()); err != nil {
			t.Fatalf("testdb: migrate: %v", err)
		}
	}
	return pool, schema
}
