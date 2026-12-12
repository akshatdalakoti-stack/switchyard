package pgstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/akshatdalakoti-stack/switchyard/internal/database"
	"github.com/akshatdalakoti-stack/switchyard/internal/events"
	"github.com/akshatdalakoti-stack/switchyard/internal/ledger"
	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
)

var _ payment.RefundStore = (*Store)(nil)

const refundColumns = `
	id, payment_id, amount, currency, status, reason, COALESCE(failure_code, ''),
	COALESCE(gateway_reference, ''), idempotency_scope, idempotency_key, created_by,
	created_at, updated_at, processed_at`

func scanRefund(row pgx.Row) (payment.Refund, error) {
	var (
		r      payment.Refund
		status string
	)
	err := row.Scan(&r.ID, &r.PaymentID, &r.Amount, &r.Currency, &status, &r.Reason, &r.FailureCode,
		&r.GatewayReference, &r.IdempotencyScope, &r.IdempotencyKey, &r.CreatedBy,
		&r.CreatedAt, &r.UpdatedAt, &r.ProcessedAt)
	if err != nil {
		return payment.Refund{}, err
	}
	r.Status = payment.RefundStatus(status)
	r.CreatedAt, r.UpdatedAt = r.CreatedAt.UTC(), r.UpdatedAt.UTC()
	if r.ProcessedAt != nil {
		t := r.ProcessedAt.UTC()
		r.ProcessedAt = &t
	}
	return r, nil
}

// lockPayment loads a payment with SELECT ... FOR UPDATE. Every refund
// operation locks the payment row first, so all refund activity for one
// payment is serialised and acquires locks in the same order (payment, then
// refund): no deadlocks, no over-refunds.
func lockPayment(ctx context.Context, tx pgx.Tx, id uuid.UUID) (payment.Payment, error) {
	p, err := scanPayment(tx.QueryRow(ctx, `SELECT `+paymentColumns+` FROM payments WHERE id = $1 FOR UPDATE`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return payment.Payment{}, payment.ErrNotFound
	}
	return p, err
}

// CreateRefund implements payment.RefundStore.
func (s *Store) CreateRefund(ctx context.Context, r *payment.Refund) (payment.Payment, error) {
	var p payment.Payment
	err := database.WithTx(ctx, s.db, func(tx pgx.Tx) error {
		// An existing refund under this key wins over every other check: a
		// retry must find its original refund even if the payment has since
		// been fully refunded.
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM refunds WHERE idempotency_scope = $1 AND idempotency_key = $2)`,
			r.IdempotencyScope, r.IdempotencyKey).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return payment.ErrDuplicateIdempotencyKey
		}

		var err error
		if p, err = lockPayment(ctx, tx, r.PaymentID); err != nil {
			return err
		}
		if !p.Status.Refundable() {
			return payment.ErrNotRefundable
		}

		var pending int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount), 0) FROM refunds WHERE payment_id = $1 AND status = 'PENDING'`, p.ID).Scan(&pending); err != nil {
			return err
		}
		remaining := p.Amount - p.RefundedAmount - pending
		if r.Amount == 0 {
			r.Amount = remaining
		}
		if r.Amount <= 0 || r.Amount > remaining {
			return &payment.RefundExceedsError{Requested: r.Amount, Remaining: max(remaining, 0)}
		}
		r.Currency = p.Currency

		err = tx.QueryRow(ctx, `
			INSERT INTO refunds (id, payment_id, amount, currency, status, reason, idempotency_scope, idempotency_key, created_by)
			VALUES ($1, $2, $3, $4, 'PENDING', $5, $6, $7, $8)
			RETURNING created_at, updated_at`,
			r.ID, r.PaymentID, r.Amount, r.Currency, r.Reason, r.IdempotencyScope, r.IdempotencyKey, r.CreatedBy,
		).Scan(&r.CreatedAt, &r.UpdatedAt)
		if database.IsPgError(err, database.CodeUniqueViolation, "refunds_idempotency_unique") {
			return payment.ErrDuplicateIdempotencyKey
		}
		return err
	})
	return p, err
}

// CompleteRefund implements payment.RefundStore.
func (s *Store) CompleteRefund(ctx context.Context, id uuid.UUID, gatewayReference string) (payment.Refund, payment.Payment, error) {
	var (
		r payment.Refund
		p payment.Payment
	)
	err := database.WithTx(ctx, s.db, func(tx pgx.Tx) error {
		var paymentID uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT payment_id FROM refunds WHERE id = $1`, id).Scan(&paymentID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return payment.ErrNotFound
			}
			return err
		}
		before, err := lockPayment(ctx, tx, paymentID)
		if err != nil {
			return err
		}

		r, err = scanRefund(tx.QueryRow(ctx, `
			UPDATE refunds SET status = 'SUCCEEDED', gateway_reference = $2, processed_at = now(), updated_at = now()
			WHERE id = $1 AND status = 'PENDING'
			RETURNING `+refundColumns, id, gatewayReference))
		if errors.Is(err, pgx.ErrNoRows) {
			return payment.ErrStatusConflict
		}
		if err != nil {
			return fmt.Errorf("mark refund succeeded: %w", err)
		}

		refunded := before.RefundedAmount + r.Amount
		next := payment.StatusPartiallyRefunded
		if refunded == before.Amount {
			next = payment.StatusRefunded
		}
		if !before.Status.CanTransitionTo(next) {
			return fmt.Errorf("%w: refund would move payment %s -> %s", payment.ErrStatusConflict, before.Status, next)
		}
		p, err = scanPayment(tx.QueryRow(ctx, `
			UPDATE payments SET status = $2, refunded_amount = $3, version = version + 1, updated_at = now()
			WHERE id = $1
			RETURNING `+paymentColumns, before.ID, string(next), refunded))
		if err != nil {
			return fmt.Errorf("update refunded payment: %w", err)
		}
		if err := insertHistory(ctx, tx, p.ID, &before.Status, next,
			fmt.Sprintf("refund %s of %s", r.ID, payment.FormatAmount(r.Amount, r.Currency))); err != nil {
			return err
		}

		j, err := ledger.RefundJournal(ledger.RefundPosting{
			RefundID: r.ID, PaymentID: p.ID, MerchantID: p.MerchantID,
			Gateway: p.Gateway, Currency: p.Currency, Amount: r.Amount,
		})
		if err != nil {
			return fmt.Errorf("build refund journal: %w", err)
		}
		if err := ledger.Post(ctx, tx, j); err != nil {
			return fmt.Errorf("post refund journal: %w", err)
		}
		return events.Enqueue(ctx, tx, events.PaymentRefunded, p.ID, events.RefundData{
			RefundID: r.ID, PaymentID: p.ID, MerchantID: p.MerchantID, Amount: r.Amount, Currency: r.Currency,
			RefundedTotal: p.RefundedAmount, PaymentStatus: string(p.Status),
			Gateway: p.Gateway, GatewayRef: r.GatewayReference,
		})
	})
	return r, p, err
}

// FailRefund implements payment.RefundStore.
func (s *Store) FailRefund(ctx context.Context, id uuid.UUID, code string) (payment.Refund, error) {
	r, err := scanRefund(s.db.QueryRow(ctx, `
		UPDATE refunds SET status = 'FAILED', failure_code = $2, processed_at = now(), updated_at = now()
		WHERE id = $1 AND status = 'PENDING'
		RETURNING `+refundColumns, id, code))
	if errors.Is(err, pgx.ErrNoRows) {
		return payment.Refund{}, payment.ErrStatusConflict
	}
	return r, err
}

// GetRefund implements payment.RefundStore.
func (s *Store) GetRefund(ctx context.Context, id uuid.UUID) (payment.Refund, error) {
	r, err := scanRefund(s.db.QueryRow(ctx, `SELECT `+refundColumns+` FROM refunds WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return payment.Refund{}, payment.ErrNotFound
	}
	return r, err
}

// FindRefundByIdempotencyKey implements payment.RefundStore.
func (s *Store) FindRefundByIdempotencyKey(ctx context.Context, scope, key string) (payment.Refund, error) {
	r, err := scanRefund(s.db.QueryRow(ctx,
		`SELECT `+refundColumns+` FROM refunds WHERE idempotency_scope = $1 AND idempotency_key = $2`, scope, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return payment.Refund{}, payment.ErrNotFound
	}
	return r, err
}

// ListRefunds implements payment.RefundStore.
func (s *Store) ListRefunds(ctx context.Context, paymentID uuid.UUID) ([]payment.Refund, error) {
	return s.queryRefunds(ctx, `SELECT `+refundColumns+` FROM refunds WHERE payment_id = $1 ORDER BY created_at, id`, paymentID)
}

// ListStuckRefunds implements payment.RefundStore.
func (s *Store) ListStuckRefunds(ctx context.Context, olderThan time.Duration, limit int) ([]payment.Refund, error) {
	return s.queryRefunds(ctx, `
		SELECT `+refundColumns+` FROM refunds
		WHERE status = 'PENDING' AND updated_at < now() - $1::bigint * interval '1 millisecond'
		ORDER BY updated_at LIMIT $2`, olderThan.Milliseconds(), limit)
}

func (s *Store) queryRefunds(ctx context.Context, sql string, args ...any) ([]payment.Refund, error) {
	rows, err := s.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []payment.Refund
	for rows.Next() {
		r, err := scanRefund(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
