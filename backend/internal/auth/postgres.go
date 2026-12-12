package auth

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/akshatdalakoti-stack/switchyard/internal/database"
)

// PGStore is the PostgreSQL implementation of Store.
type PGStore struct{ db *pgxpool.Pool }

// NewPGStore returns a PGStore.
func NewPGStore(pool *pgxpool.Pool) *PGStore { return &PGStore{db: pool} }

var _ Store = (*PGStore)(nil)

const userColumns = `id, email, role, active, created_at, last_login_at, token_version`

func scanUser(row pgx.Row, extra ...any) (User, error) {
	var (
		u    User
		role string
		last *time.Time
	)
	dest := append([]any{&u.ID, &u.Email, &role, &u.Active, &u.CreatedAt, &last, &u.TokenVersion}, extra...)
	if err := row.Scan(dest...); err != nil {
		return User{}, err
	}
	u.Role = Role(role)
	u.CreatedAt = u.CreatedAt.UTC()
	if last != nil {
		t := last.UTC()
		u.LastLoginAt = &t
	}
	return u, nil
}

// CreateUser implements Store.
func (s *PGStore) CreateUser(ctx context.Context, u User, passwordHash string) (User, error) {
	out, err := scanUser(s.db.QueryRow(ctx, `
		INSERT INTO users (id, email, password_hash, role, active)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING `+userColumns,
		u.ID, u.Email, passwordHash, string(u.Role), u.Active))
	if database.IsPgError(err, database.CodeUniqueViolation, "users_email_key") {
		return User{}, ErrEmailTaken
	}
	return out, err
}

// UserByEmail implements Store.
func (s *PGStore) UserByEmail(ctx context.Context, email string) (User, string, error) {
	var hash string
	u, err := scanUser(s.db.QueryRow(ctx, `SELECT `+userColumns+`, password_hash FROM users WHERE email = $1`, email), &hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, "", ErrUserNotFound
	}
	return u, hash, err
}

// ListUsers implements Store.
func (s *PGStore) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.Query(ctx, `SELECT `+userColumns+` FROM users ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// CountUsers implements Store.
func (s *PGStore) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&n)
	return n, err
}

// TouchLogin implements Store.
func (s *PGStore) TouchLogin(ctx context.Context, id uuid.UUID) error {
	_, err := s.db.Exec(ctx, `UPDATE users SET last_login_at = now() WHERE id = $1`, id)
	return err
}

// SessionState implements Store.
func (s *PGStore) SessionState(ctx context.Context, userID, jti uuid.UUID) (SessionState, error) {
	var (
		st   SessionState
		role string
	)
	err := s.db.QueryRow(ctx, `
		SELECT active, role, token_version,
		       EXISTS (SELECT 1 FROM revoked_tokens WHERE jti = $2)
		FROM users WHERE id = $1`, userID, jti).Scan(&st.Active, &role, &st.Version, &st.Revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return SessionState{}, ErrUserNotFound
	}
	st.Role = Role(role)
	return st, err
}

// RevokeToken implements Store. It also deletes revocations whose tokens
// have expired anyway, so the table holds only signed-out tokens that are
// still within their lifetime.
func (s *PGStore) RevokeToken(ctx context.Context, jti, userID uuid.UUID, expiresAt time.Time) error {
	_, err := s.db.Exec(ctx, `
		WITH expired AS (
			DELETE FROM revoked_tokens WHERE expires_at < now() - interval '5 minutes'
		)
		INSERT INTO revoked_tokens (jti, user_id, expires_at) VALUES ($1, $2, $3)
		ON CONFLICT (jti) DO NOTHING`, jti, userID, expiresAt)
	return err
}

// UpdateUser implements Store. The version is raised in the same statement
// as the change, comparing against the row's values under its lock, so two
// concurrent updates cannot both see "no change" and skip the bump.
func (s *PGStore) UpdateUser(ctx context.Context, id uuid.UUID, ch UserChanges) (User, error) {
	var role *string
	if ch.Role != nil {
		r := string(*ch.Role)
		role = &r
	}
	u, err := scanUser(s.db.QueryRow(ctx, `
		UPDATE users SET
			role   = COALESCE($2, role),
			active = COALESCE($3, active),
			token_version = token_version +
				CASE WHEN COALESCE($2, role) <> role OR COALESCE($3, active) <> active THEN 1 ELSE 0 END
		WHERE id = $1
		RETURNING `+userColumns, id, role, ch.Active))
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrUserNotFound
	}
	return u, err
}

// BumpTokenVersion implements Store.
func (s *PGStore) BumpTokenVersion(ctx context.Context, id uuid.UUID) error {
	tag, err := s.db.Exec(ctx, `UPDATE users SET token_version = token_version + 1 WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrUserNotFound
	}
	return nil
}
