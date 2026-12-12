package idempotency

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/akshatdalakoti-stack/switchyard/internal/database"
)

// PGStore is the PostgreSQL implementation of Store.
type PGStore struct{ db *pgxpool.Pool }

// NewPGStore returns a PGStore.
func NewPGStore(pool *pgxpool.Pool) *PGStore { return &PGStore{db: pool} }

var _ Store = (*PGStore)(nil)

// Begin implements Store.
//
// The fast path is a single INSERT ... ON CONFLICT DO NOTHING: whichever of
// several concurrent requests inserts the row owns the key; PostgreSQL's
// unique index arbitrates, so there is no check-then-act race. Everyone else
// reads the existing row under SELECT ... FOR UPDATE, which serialises the
// rare takeover of an expired lease.
func (s *PGStore) Begin(ctx context.Context, scope, key, path, hash string, lease, retention time.Duration) (BeginResult, error) {
	// A row can disappear between the INSERT conflict and the SELECT (it was
	// released or expired by the janitor). Retrying the claim handles that.
	for range 3 {
		res, retry, err := s.tryBegin(ctx, scope, key, path, hash, lease, retention)
		if err != nil || !retry {
			return res, err
		}
	}
	return BeginResult{}, errors.New("idempotency: key state kept changing; giving up")
}

func (s *PGStore) tryBegin(ctx context.Context, scope, key, path, hash string, lease, retention time.Duration) (res BeginResult, retry bool, err error) {
	err = database.WithTx(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO idempotency_keys (scope, key, request_hash, request_path, status, locked_until, expires_at)
			VALUES ($1, $2, $3, $4, 'IN_PROGRESS', now() + $5::bigint * interval '1 millisecond', now() + $6::bigint * interval '1 millisecond')
			ON CONFLICT (scope, key) DO NOTHING`,
			scope, key, hash, path, lease.Milliseconds(), retention.Milliseconds())
		if err != nil {
			return fmt.Errorf("claim key: %w", err)
		}
		if tag.RowsAffected() == 1 {
			res = BeginResult{Outcome: Started}
			return nil
		}

		var (
			storedHash, storedPath, status string
			leaseActive, expired           bool
			respStatus                     *int
			respBody                       []byte
			respHeaders                    map[string]string
		)
		err = tx.QueryRow(ctx, `
			SELECT request_hash, request_path, status,
			       COALESCE(locked_until > now(), false), expires_at < now(),
			       response_status, response_body, response_headers
			FROM idempotency_keys
			WHERE scope = $1 AND key = $2
			FOR UPDATE`, scope, key).
			Scan(&storedHash, &storedPath, &status, &leaseActive, &expired, &respStatus, &respBody, &respHeaders)
		if errors.Is(err, pgx.ErrNoRows) {
			retry = true
			return nil
		}
		if err != nil {
			return fmt.Errorf("read key: %w", err)
		}

		switch {
		case expired:
			// Past retention: the key is free to start over. (Payment
			// de-duplication does not depend on this table, so even a
			// reused expired key cannot create a second payment.)
			_, err = tx.Exec(ctx, `
				UPDATE idempotency_keys SET
					request_hash = $3, request_path = $4, status = 'IN_PROGRESS',
					locked_until = now() + $5::bigint * interval '1 millisecond', response_status = NULL,
					response_body = NULL, response_headers = '{}'::jsonb,
					created_at = now(), completed_at = NULL, expires_at = now() + $6::bigint * interval '1 millisecond'
				WHERE scope = $1 AND key = $2`, scope, key, hash, path, lease.Milliseconds(), retention.Milliseconds())
			res = BeginResult{Outcome: Started}
			return err

		case storedHash != hash || storedPath != path:
			res = BeginResult{Outcome: Mismatch}

		case status == "COMPLETED":
			res = BeginResult{Outcome: Replay, Record: Record{Status: *respStatus, Body: respBody, Headers: respHeaders}}

		case leaseActive:
			res = BeginResult{Outcome: InProgress}

		default:
			// The previous holder crashed or released its lease: take over.
			_, err = tx.Exec(ctx, `
				UPDATE idempotency_keys SET locked_until = now() + $3::bigint * interval '1 millisecond'
				WHERE scope = $1 AND key = $2`, scope, key, lease.Milliseconds())
			res = BeginResult{Outcome: Started}
			return err
		}
		return nil
	})
	return res, retry, err
}

// Complete implements Store.
func (s *PGStore) Complete(ctx context.Context, scope, key string, rec Record) error {
	headers := rec.Headers
	if headers == nil {
		headers = map[string]string{}
	}
	_, err := s.db.Exec(ctx, `
		UPDATE idempotency_keys SET
			status = 'COMPLETED', locked_until = NULL, response_status = $3,
			response_body = $4, response_headers = $5, completed_at = now()
		WHERE scope = $1 AND key = $2`, scope, key, rec.Status, rec.Body, headers)
	return err
}

// Unlock implements Store.
func (s *PGStore) Unlock(ctx context.Context, scope, key string) error {
	_, err := s.db.Exec(ctx, `
		UPDATE idempotency_keys SET locked_until = now()
		WHERE scope = $1 AND key = $2 AND status = 'IN_PROGRESS'`, scope, key)
	return err
}

// Release implements Store.
func (s *PGStore) Release(ctx context.Context, scope, key string) error {
	_, err := s.db.Exec(ctx, `
		DELETE FROM idempotency_keys WHERE scope = $1 AND key = $2 AND status = 'IN_PROGRESS'`, scope, key)
	return err
}

// DeleteExpired implements Store.
func (s *PGStore) DeleteExpired(ctx context.Context, limit int) (int64, error) {
	tag, err := s.db.Exec(ctx, `
		DELETE FROM idempotency_keys
		WHERE ctid IN (SELECT ctid FROM idempotency_keys WHERE expires_at < now() LIMIT $1)`, limit)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
