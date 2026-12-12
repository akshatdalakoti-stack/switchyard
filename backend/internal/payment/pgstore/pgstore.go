// Package pgstore is the PostgreSQL implementation of payment.Store.
package pgstore

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/akshatdalakoti-stack/switchyard/internal/database"
	"github.com/akshatdalakoti-stack/switchyard/internal/events"
	"github.com/akshatdalakoti-stack/switchyard/internal/ledger"
	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
	"github.com/akshatdalakoti-stack/switchyard/internal/paymethod"
)

// Store persists payments in PostgreSQL. It is safe for concurrent use.
type Store struct {
	db *pgxpool.Pool
}

// New returns a Store backed by pool.
func New(pool *pgxpool.Pool) *Store { return &Store{db: pool} }

var _ payment.Store = (*Store)(nil)

// paymentColumns is the column list every payment query selects, in the order
// scanPayment expects.
const paymentColumns = `
	id, merchant_id, customer_id, amount, currency, method_type, payment_token,
	status, COALESCE(failure_code, ''), COALESCE(failure_message, ''),
	COALESCE(gateway, ''), COALESCE(gateway_reference, ''),
	COALESCE(gateway_fee, 0), COALESCE(platform_fee, 0), refunded_amount,
	description, metadata, COALESCE(idempotency_scope, ''), COALESCE(idempotency_key, ''),
	created_by, version, created_at, updated_at, processed_at`

func scanPayment(row pgx.Row) (payment.Payment, error) {
	var (
		p           payment.Payment
		methodType  string
		status      string
		processedAt *time.Time
	)
	err := row.Scan(
		&p.ID, &p.MerchantID, &p.CustomerID, &p.Amount, &p.Currency, &methodType, &p.Method.Token,
		&status, &p.FailureCode, &p.FailureMessage,
		&p.Gateway, &p.GatewayReference,
		&p.GatewayFee, &p.PlatformFee, &p.RefundedAmount,
		&p.Description, &p.Metadata, &p.IdempotencyScope, &p.IdempotencyKey,
		&p.CreatedBy, &p.Version, &p.CreatedAt, &p.UpdatedAt, &processedAt,
	)
	if err != nil {
		return payment.Payment{}, err
	}
	p.Method.Type = paymethod.Type(methodType)
	if inst, ok := paymethod.Lookup(p.Method.Token); ok {
		p.Method.Brand = inst.Brand
	}
	p.Status = payment.Status(status)
	if processedAt != nil {
		t := processedAt.UTC()
		p.ProcessedAt = &t
	}
	p.CreatedAt = p.CreatedAt.UTC()
	p.UpdatedAt = p.UpdatedAt.UTC()
	if p.Metadata == nil {
		p.Metadata = map[string]string{}
	}
	return p, nil
}

// GetMerchant implements payment.Store.
func (s *Store) GetMerchant(ctx context.Context, id string) (payment.Merchant, error) {
	var m payment.Merchant
	var status string
	err := s.db.QueryRow(ctx, `SELECT id, name, status FROM merchants WHERE id = $1`, id).
		Scan(&m.ID, &m.Name, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return payment.Merchant{}, payment.ErrMerchantNotFound
	}
	if err != nil {
		return payment.Merchant{}, err
	}
	m.Active = status == "ACTIVE"
	return m, nil
}

// Create implements payment.Store.
func (s *Store) Create(ctx context.Context, p *payment.Payment, reason string) error {
	return database.WithTx(ctx, s.db, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			INSERT INTO payments (
				id, merchant_id, customer_id, amount, currency, method_type,
				payment_token, status, description, metadata,
				idempotency_scope, idempotency_key, created_by
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, NULLIF($11, ''), NULLIF($12, ''), $13)
			RETURNING version, created_at, updated_at`,
			p.ID, p.MerchantID, p.CustomerID, p.Amount, p.Currency, string(p.Method.Type),
			p.Method.Token, string(p.Status), p.Description, p.Metadata,
			p.IdempotencyScope, p.IdempotencyKey, p.CreatedBy,
		).Scan(&p.Version, &p.CreatedAt, &p.UpdatedAt)
		if err != nil {
			if database.IsPgError(err, database.CodeUniqueViolation, "payments_idempotency_unique") {
				return payment.ErrDuplicateIdempotencyKey
			}
			if database.IsPgError(err, database.CodeForeignKeyViolation, "") {
				return payment.ErrMerchantNotFound
			}
			return fmt.Errorf("insert payment: %w", err)
		}
		p.CreatedAt, p.UpdatedAt = p.CreatedAt.UTC(), p.UpdatedAt.UTC()
		if err := insertHistory(ctx, tx, p.ID, nil, p.Status, reason); err != nil {
			return err
		}
		return events.Enqueue(ctx, tx, events.PaymentCreated, p.ID, paymentEvent(*p))
	})
}

// paymentEvent is the event payload describing p.
func paymentEvent(p payment.Payment) events.PaymentData {
	return events.PaymentData{
		PaymentID: p.ID, MerchantID: p.MerchantID, CustomerID: p.CustomerID,
		Amount: p.Amount, Currency: p.Currency, MethodType: string(p.Method.Type), Status: string(p.Status),
		Gateway: p.Gateway, GatewayReference: p.GatewayReference,
		GatewayFee: p.GatewayFee, PlatformFee: p.PlatformFee,
		FailureCode: p.FailureCode, FailureMessage: p.FailureMessage,
	}
}

// Transition implements payment.Store.
//
// The UPDATE's WHERE clause includes the expected current status, so the
// check and the write are one atomic statement: under concurrency exactly one
// caller's UPDATE matches the row, and every other caller sees zero rows
// affected and gets ErrStatusConflict. Row-level locking inside PostgreSQL
// serialises the competing UPDATEs; no application lock is needed.
//
// A transition to SUCCESS also books the capture in the ledger, inside the
// same transaction: the payment can never be SUCCESS without its journal,
// and a journal can never exist for a payment that did not commit as SUCCESS.
func (s *Store) Transition(ctx context.Context, id uuid.UUID, from, to payment.Status, upd payment.Update, reason string) (payment.Payment, error) {
	if !from.CanTransitionTo(to) {
		return payment.Payment{}, fmt.Errorf("%w: %s -> %s is not a legal transition", payment.ErrStatusConflict, from, to)
	}

	var gwFee, platformFee *int64
	if upd.Fees != nil {
		gwFee, platformFee = &upd.Fees.Gateway, &upd.Fees.Platform
	}
	if to == payment.StatusSuccess && upd.Fees == nil {
		return payment.Payment{}, errors.New("pgstore: a capture must carry its fees")
	}

	var out payment.Payment
	err := database.WithTx(ctx, s.db, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			UPDATE payments SET
				status            = $3,
				failure_code      = COALESCE(NULLIF($4, ''), failure_code),
				failure_message   = COALESCE(NULLIF($5, ''), failure_message),
				gateway           = COALESCE(NULLIF($6, ''), gateway),
				gateway_reference = COALESCE(NULLIF($7, ''), gateway_reference),
				processed_at      = CASE WHEN $8 THEN now() ELSE processed_at END,
				gateway_fee       = COALESCE($9, gateway_fee),
				platform_fee      = COALESCE($10, platform_fee),
				version           = version + 1,
				updated_at        = now()
			WHERE id = $1 AND status = $2
			RETURNING `+paymentColumns,
			id, string(from), string(to),
			upd.FailureCode, upd.FailureMessage, upd.Gateway, upd.GatewayReference, upd.MarkProcessed,
			gwFee, platformFee,
		)
		p, err := scanPayment(row)
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payments WHERE id = $1)`, id).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return payment.ErrNotFound
			}
			return payment.ErrStatusConflict
		}
		if err != nil {
			return fmt.Errorf("update payment status: %w", err)
		}
		out = p
		if err := insertHistory(ctx, tx, id, &from, to, reason); err != nil {
			return err
		}
		if err := insertAttempts(ctx, tx, id, upd.Attempts); err != nil {
			return err
		}
		switch to {
		case payment.StatusSuccess:
			if err := events.Enqueue(ctx, tx, events.PaymentProcessed, id, paymentEvent(p)); err != nil {
				return err
			}
		case payment.StatusFailed:
			if err := events.Enqueue(ctx, tx, events.PaymentFailed, id, paymentEvent(p)); err != nil {
				return err
			}
		}
		if to == payment.StatusSuccess {
			return postCapture(ctx, tx, p)
		}
		return nil
	})
	return out, err
}

func postCapture(ctx context.Context, tx pgx.Tx, p payment.Payment) error {
	j, err := ledger.CaptureJournal(ledger.Capture{
		PaymentID:   p.ID,
		MerchantID:  p.MerchantID,
		Gateway:     p.Gateway,
		Currency:    p.Currency,
		Amount:      p.Amount,
		GatewayFee:  p.GatewayFee,
		PlatformFee: p.PlatformFee,
	})
	if err != nil {
		return fmt.Errorf("build capture journal: %w", err)
	}
	if err := ledger.Post(ctx, tx, j); err != nil {
		return fmt.Errorf("post capture journal: %w", err)
	}
	return nil
}

func insertHistory(ctx context.Context, tx pgx.Tx, id uuid.UUID, from *payment.Status, to payment.Status, reason string) error {
	var fromStr *string
	if from != nil {
		s := string(*from)
		fromStr = &s
	}
	_, err := tx.Exec(ctx,
		`INSERT INTO payment_status_history (payment_id, from_status, to_status, reason) VALUES ($1, $2, $3, $4)`,
		id, fromStr, string(to), reason)
	if err != nil {
		return fmt.Errorf("insert status history: %w", err)
	}
	return nil
}

// Get implements payment.Store.
func (s *Store) Get(ctx context.Context, id uuid.UUID) (payment.Payment, error) {
	p, err := scanPayment(s.db.QueryRow(ctx, `SELECT `+paymentColumns+` FROM payments WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return payment.Payment{}, payment.ErrNotFound
	}
	return p, err
}

// FindByIdempotencyKey implements payment.Store.
func (s *Store) FindByIdempotencyKey(ctx context.Context, scope, key string) (payment.Payment, error) {
	p, err := scanPayment(s.db.QueryRow(ctx,
		`SELECT `+paymentColumns+` FROM payments WHERE idempotency_scope = $1 AND idempotency_key = $2`, scope, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return payment.Payment{}, payment.ErrNotFound
	}
	return p, err
}

// ListStuck implements payment.Store. It is served by the partial index
// payments_in_flight_idx, which only contains non-terminal payments, so the
// scan stays small no matter how much history accumulates.
func (s *Store) ListStuck(ctx context.Context, olderThan time.Duration, limit int) ([]payment.Payment, error) {
	rows, err := s.db.Query(ctx, `
		SELECT `+paymentColumns+` FROM payments
		WHERE status IN ('PENDING', 'PROCESSING')
		  AND updated_at < now() - $1::bigint * interval '1 millisecond'
		ORDER BY updated_at
		LIMIT $2`, olderThan.Milliseconds(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []payment.Payment
	for rows.Next() {
		p, err := scanPayment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func insertAttempts(ctx context.Context, tx pgx.Tx, id uuid.UUID, attempts []payment.Attempt) error {
	if len(attempts) == 0 {
		return nil
	}
	var (
		gateways, outcomes, errs = make([]string, len(attempts)), make([]string, len(attempts)), make([]string, len(attempts))
		latencies                = make([]int64, len(attempts))
		starts                   = make([]time.Time, len(attempts))
	)
	for i, a := range attempts {
		gateways[i], outcomes[i], errs[i] = a.Gateway, string(a.Outcome), a.Error
		latencies[i], starts[i] = max(a.LatencyMS, 0), a.StartedAt
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO payment_attempts (payment_id, gateway, outcome, latency_ms, error, created_at)
		SELECT $1, g, o, l, NULLIF(e, ''), s
		FROM unnest($2::text[], $3::text[], $4::bigint[], $5::text[], $6::timestamptz[]) AS t(g, o, l, e, s)`,
		id, gateways, outcomes, latencies, errs, starts)
	if err != nil {
		return fmt.Errorf("insert payment attempts: %w", err)
	}
	return nil
}

// Attempts implements payment.Store.
func (s *Store) Attempts(ctx context.Context, id uuid.UUID) ([]payment.Attempt, error) {
	rows, err := s.db.Query(ctx, `
		SELECT gateway, outcome, latency_ms, COALESCE(error, ''), created_at
		FROM payment_attempts WHERE payment_id = $1 ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []payment.Attempt{}
	for rows.Next() {
		var (
			a       payment.Attempt
			outcome string
		)
		if err := rows.Scan(&a.Gateway, &outcome, &a.LatencyMS, &a.Error, &a.StartedAt); err != nil {
			return nil, err
		}
		a.Outcome, a.StartedAt = payment.AttemptOutcome(outcome), a.StartedAt.UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}

// History implements payment.Store.
func (s *Store) History(ctx context.Context, id uuid.UUID) ([]payment.StatusChange, error) {
	rows, err := s.db.Query(ctx, `
		SELECT from_status, to_status, reason, created_at
		FROM payment_status_history WHERE payment_id = $1 ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []payment.StatusChange
	for rows.Next() {
		var (
			from *string
			to   string
			c    payment.StatusChange
		)
		if err := rows.Scan(&from, &to, &c.Reason, &c.CreatedAt); err != nil {
			return nil, err
		}
		if from != nil {
			st := payment.Status(*from)
			c.From = &st
		}
		c.To = payment.Status(to)
		c.CreatedAt = c.CreatedAt.UTC()
		out = append(out, c)
	}
	return out, rows.Err()
}

// List implements payment.Store using keyset pagination on (created_at, id),
// which is served directly by the payments_*_created_idx indexes.
func (s *Store) List(ctx context.Context, f payment.ListFilter) (payment.Page, error) {
	var (
		where []string
		args  []any
	)
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}

	if f.MerchantID != "" {
		where = append(where, "merchant_id = "+arg(f.MerchantID))
	}
	if f.CustomerID != "" {
		where = append(where, "customer_id = "+arg(f.CustomerID))
	}
	if len(f.Statuses) > 0 {
		ss := make([]string, len(f.Statuses))
		for i, st := range f.Statuses {
			ss[i] = string(st)
		}
		where = append(where, "status = ANY("+arg(ss)+")")
	}
	if f.Currency != "" {
		where = append(where, "currency = "+arg(f.Currency))
	}
	if f.MinAmount > 0 {
		where = append(where, "amount >= "+arg(f.MinAmount))
	}
	if f.MaxAmount > 0 {
		where = append(where, "amount <= "+arg(f.MaxAmount))
	}
	if !f.CreatedFrom.IsZero() {
		where = append(where, "created_at >= "+arg(f.CreatedFrom))
	}
	if !f.CreatedTo.IsZero() {
		where = append(where, "created_at <= "+arg(f.CreatedTo))
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		if id, err := uuid.Parse(q); err == nil {
			where = append(where, "id = "+arg(id))
		} else {
			esc := escapeLike(q)
			where = append(where, fmt.Sprintf("(customer_id ILIKE %s OR description ILIKE %s)",
				arg(esc+"%"), arg("%"+esc+"%")))
		}
	}
	if f.After != nil {
		where = append(where, fmt.Sprintf("(created_at, id) < (%s, %s)", arg(f.After.CreatedAt), arg(f.After.ID)))
	}

	sql := `SELECT ` + paymentColumns + ` FROM payments`
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	// Fetch one extra row to learn whether another page exists without a
	// separate COUNT(*), which would scan every matching row.
	sql += " ORDER BY created_at DESC, id DESC LIMIT " + arg(f.Limit+1)

	rows, err := s.db.Query(ctx, sql, args...)
	if err != nil {
		return payment.Page{}, err
	}
	defer rows.Close()

	var out []payment.Payment
	for rows.Next() {
		p, err := scanPayment(rows)
		if err != nil {
			return payment.Page{}, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return payment.Page{}, err
	}

	page := payment.Page{Payments: out}
	if len(out) > f.Limit {
		page.Payments = out[:f.Limit]
		last := page.Payments[f.Limit-1]
		page.Next = &payment.Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	return page, nil
}

// escapeLike escapes LIKE wildcards so user search text is matched literally.
func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
