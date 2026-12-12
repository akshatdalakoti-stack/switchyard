package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// migrationLockID is an arbitrary constant used as the Postgres advisory lock
// key. When several API instances boot at once, only one applies migrations;
// the others block on the lock and then find nothing left to do.
const migrationLockID int64 = 0x67706179 // "gpay" in ASCII

// Migration files are named NNNN_description.sql and applied in version order.
// Migrations are forward-only: a mistake is fixed by a new migration, never by
// editing or rolling back an applied one. That mirrors how schema changes ship
// in production, where "down" migrations that drop data are rarely safe.
var migrationName = regexp.MustCompile(`^(\d{4})_([a-z0-9_]+)\.sql$`)

type migration struct {
	version  int64
	name     string
	sql      string
	checksum string
}

// Migrate applies every pending migration found in fsys. Each migration runs
// in its own transaction together with the row that records it, so a failed
// migration leaves no partial schema behind and is retried on the next start.
//
// The checksum of every already-applied migration is compared against the file
// on disk; a mismatch means someone edited history and Migrate refuses to run.
func Migrate(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS, log *slog.Logger) (applied int, err error) {
	migrations, err := loadMigrations(fsys)
	if err != nil {
		return 0, err
	}

	conn, err := pool.Acquire(ctx)
	if err != nil {
		return 0, fmt.Errorf("migrate: acquire connection: %w", err)
	}
	defer conn.Release()

	// Session-level advisory lock, held on this one connection for the whole
	// run.
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationLockID); err != nil {
		return 0, fmt.Errorf("migrate: acquire lock: %w", err)
	}
	defer func() {
		// Use a fresh context: ctx may be cancelled, and a lock left held would
		// block every future migration on this connection's session.
		if _, uerr := conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, migrationLockID); uerr != nil && err == nil {
			err = fmt.Errorf("migrate: release lock: %w", uerr)
		}
	}()

	if _, err := conn.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    BIGINT      PRIMARY KEY,
			name       TEXT        NOT NULL,
			checksum   TEXT        NOT NULL,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`); err != nil {
		return 0, fmt.Errorf("migrate: create schema_migrations: %w", err)
	}

	done := map[int64]string{}
	rows, err := conn.Query(ctx, `SELECT version, checksum FROM schema_migrations`)
	if err != nil {
		return 0, fmt.Errorf("migrate: read applied versions: %w", err)
	}
	for rows.Next() {
		var v int64
		var sum string
		if err := rows.Scan(&v, &sum); err != nil {
			rows.Close()
			return 0, fmt.Errorf("migrate: scan: %w", err)
		}
		done[v] = sum
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("migrate: read applied versions: %w", err)
	}

	for _, m := range migrations {
		if sum, ok := done[m.version]; ok {
			if sum != m.checksum {
				return applied, fmt.Errorf("migrate: migration %04d_%s was modified after being applied (checksum mismatch); add a new migration instead", m.version, m.name)
			}
			continue
		}

		err := WithTx(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, m.sql); err != nil {
				return err
			}
			_, err := tx.Exec(ctx,
				`INSERT INTO schema_migrations (version, name, checksum) VALUES ($1, $2, $3)`,
				m.version, m.name, m.checksum)
			return err
		})
		if err != nil {
			return applied, fmt.Errorf("migrate: apply %04d_%s: %w", m.version, m.name, err)
		}
		applied++
		log.Info("applied migration", slog.Int64("version", m.version), slog.String("name", m.name))
	}
	return applied, nil
}

func loadMigrations(fsys fs.FS) ([]migration, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("migrate: list migrations: %w", err)
	}

	var out []migration
	seen := map[int64]string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		// A misnamed .sql file is an error rather than silently ignored: it
		// is almost certainly a migration someone expects to run.
		match := migrationName.FindStringSubmatch(e.Name())
		if match == nil {
			return nil, fmt.Errorf("migrate: %q does not match NNNN_name.sql", e.Name())
		}
		version, _ := strconv.ParseInt(match[1], 10, 64)
		if prev, dup := seen[version]; dup {
			return nil, fmt.Errorf("migrate: version %04d used by both %s and %s", version, prev, e.Name())
		}
		seen[version] = e.Name()

		body, err := fs.ReadFile(fsys, e.Name())
		if err != nil {
			return nil, fmt.Errorf("migrate: read %s: %w", e.Name(), err)
		}
		sum := sha256.Sum256(body)
		out = append(out, migration{
			version:  version,
			name:     match[2],
			sql:      string(body),
			checksum: hex.EncodeToString(sum[:]),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	return out, nil
}
