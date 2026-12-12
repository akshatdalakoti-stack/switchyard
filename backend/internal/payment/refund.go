package payment

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
)

// RefundStatus is the lifecycle state of a refund.
type RefundStatus string

const (
	// RefundPending: the amount is reserved against the payment and the
	// gateway is being asked to return it.
	RefundPending RefundStatus = "PENDING"
	// RefundSucceeded: the gateway returned the funds; the refund is booked
	// in the ledger and counted in the payment's refunded_amount.
	RefundSucceeded RefundStatus = "SUCCEEDED"
	// RefundFailed: the gateway refused or failed; the reservation is
	// released and nothing was booked.
	RefundFailed RefundStatus = "FAILED"
)

// Refund returns part or all of a captured payment.
type Refund struct {
	ID               uuid.UUID
	PaymentID        uuid.UUID
	Amount           int64
	Currency         string
	Status           RefundStatus
	Reason           string
	FailureCode      string
	GatewayReference string
	IdempotencyScope string
	IdempotencyKey   string
	CreatedBy        *uuid.UUID
	CreatedAt        time.Time
	UpdatedAt        time.Time
	ProcessedAt      *time.Time
}

// RefundStore persists refunds. Every method that changes money runs as one
// database transaction that locks the payment row first, so concurrent
// refunds for the same payment are serialised and can never over-refund.
type RefundStore interface {
	// CreateRefund locks the payment, checks it is refundable and that
	// r.Amount (0 = everything still refundable) does not exceed the payment
	// amount minus succeeded and pending refunds, then inserts r as PENDING.
	// That reservation is what prevents two concurrent refunds from both
	// passing the check. It fills r.Amount, r.Currency and timestamps and
	// returns the payment.
	//
	// Errors: ErrNotFound, ErrNotRefundable, *RefundExceedsError,
	// ErrDuplicateIdempotencyKey.
	CreateRefund(ctx context.Context, r *Refund) (Payment, error)

	// CompleteRefund marks a PENDING refund SUCCEEDED, adds it to the
	// payment's refunded_amount, moves the payment to PARTIALLY_REFUNDED or
	// REFUNDED, records the status change and posts the refund journal, all
	// in one transaction. ErrStatusConflict if the refund is not PENDING.
	CompleteRefund(ctx context.Context, id uuid.UUID, gatewayReference string) (Refund, Payment, error)

	// FailRefund marks a PENDING refund FAILED, releasing its reservation.
	FailRefund(ctx context.Context, id uuid.UUID, code string) (Refund, error)

	GetRefund(ctx context.Context, id uuid.UUID) (Refund, error)
	FindRefundByIdempotencyKey(ctx context.Context, scope, key string) (Refund, error)
	ListRefunds(ctx context.Context, paymentID uuid.UUID) ([]Refund, error)
	ListStuckRefunds(ctx context.Context, olderThan time.Duration, limit int) ([]Refund, error)
}

// Refund errors.
var ErrNotRefundable = errors.New("payment is not refundable in its current status")

// RefundExceedsError reports a refund larger than what is left to refund.
type RefundExceedsError struct {
	Requested, Remaining int64
}

func (e *RefundExceedsError) Error() string {
	return fmt.Sprintf("refund of %d exceeds the refundable amount %d", e.Requested, e.Remaining)
}

// RefundInput is a refund request.
type RefundInput struct {
	PaymentID uuid.UUID
	// Amount in minor units; 0 refunds everything still refundable.
	Amount           int64
	Reason           string
	IdempotencyScope string
	IdempotencyKey   string
	CreatedBy        uuid.UUID
}

const maxRefundReasonLen = 200

// Refund creates and processes a refund, returning it in its final state
// (SUCCEEDED or FAILED), or PENDING if its outcome could not be recorded yet.
//
//	lock payment, reserve amount (PENDING) → gateway refund
//	  → success: one tx: refund SUCCEEDED + payment refunded_amount/status
//	                     + status history + ledger journal
//	  → failure: refund FAILED (reservation released)
func (s *Service) Refund(ctx context.Context, in RefundInput) (Refund, error) {
	if s.refunds == nil {
		return Refund{}, apperror.Internal(errors.New("refunds are not configured"))
	}

	var errs []apperror.FieldError
	if in.Amount < 0 {
		errs = append(errs, apperror.FieldError{Field: "amount", Issue: "must be a positive integer in minor units, or omitted to refund the remaining amount"})
	}
	if utf8.RuneCountInString(in.Reason) > maxRefundReasonLen {
		errs = append(errs, apperror.FieldError{Field: "reason", Issue: fmt.Sprintf("must be at most %d characters", maxRefundReasonLen)})
	}
	if in.IdempotencyScope == "" || in.IdempotencyKey == "" {
		errs = append(errs, apperror.FieldError{Field: "idempotency_key", Issue: "is required (send the Idempotency-Key header)"})
	}
	if len(errs) > 0 {
		return Refund{}, apperror.Validation(errs...)
	}

	id, err := s.newID()
	if err != nil {
		return Refund{}, apperror.Internal(err)
	}
	r := &Refund{
		ID:               id,
		PaymentID:        in.PaymentID,
		Amount:           in.Amount,
		Status:           RefundPending,
		Reason:           in.Reason,
		IdempotencyScope: in.IdempotencyScope,
		IdempotencyKey:   in.IdempotencyKey,
	}
	if in.CreatedBy != uuid.Nil {
		by := in.CreatedBy
		r.CreatedBy = &by
	}

	// Once the reservation may exist, finish regardless of the client.
	ctx = context.WithoutCancel(ctx)

	p, err := s.refunds.CreateRefund(ctx, r)
	var exceeds *RefundExceedsError
	switch {
	case errors.Is(err, ErrDuplicateIdempotencyKey):
		existing, ferr := s.refunds.FindRefundByIdempotencyKey(ctx, in.IdempotencyScope, in.IdempotencyKey)
		if ferr != nil {
			return Refund{}, apperror.Internal(ferr)
		}
		if existing.PaymentID != in.PaymentID {
			return Refund{}, apperror.New(422, apperror.CodeIdempotencyKeyReused,
				"this Idempotency-Key was already used for a refund of a different payment")
		}
		return s.ResumeRefund(ctx, existing)
	case errors.Is(err, ErrNotFound):
		return Refund{}, apperror.NotFound("payment")
	case errors.Is(err, ErrNotRefundable):
		return Refund{}, apperror.Conflict(fmt.Sprintf("payment is %s; only SUCCESS or PARTIALLY_REFUNDED payments can be refunded", p.Status))
	case errors.As(err, &exceeds):
		return Refund{}, apperror.Validation(apperror.FieldError{Field: "amount",
			Issue: fmt.Sprintf("exceeds the refundable amount (%d %s remaining)", exceeds.Remaining, p.Currency)})
	case err != nil:
		return Refund{}, apperror.Internal(fmt.Errorf("create refund: %w", err))
	}

	log := s.log(ctx, p.ID).With(slog.String("refund_id", r.ID.String()))
	log.InfoContext(ctx, "refund created", slog.Int64("amount", r.Amount), slog.String("currency", r.Currency))
	return s.processRefund(ctx, *r, p, log)
}

// ResumeRefund drives a refund to a final state from wherever it stopped. A
// PENDING refund is re-sent to the gateway with the same refund ID (the
// gateway's idempotency key), so a refund that already happened there is
// reported back rather than repeated.
func (s *Service) ResumeRefund(ctx context.Context, r Refund) (Refund, error) {
	if r.Status != RefundPending {
		return r, nil
	}
	ctx = context.WithoutCancel(ctx)
	p, err := s.store.Get(ctx, r.PaymentID)
	if err != nil {
		return r, apperror.Internal(fmt.Errorf("load payment for refund: %w", err))
	}
	return s.processRefund(ctx, r, p, s.log(ctx, p.ID).With(slog.String("refund_id", r.ID.String())))
}

func (s *Service) processRefund(ctx context.Context, r Refund, p Payment, log *slog.Logger) (Refund, error) {
	gctx, cancel := context.WithTimeout(ctx, s.gatewayTimeout)
	res, gerr := s.processor.Refund(gctx, RefundRequest{
		RefundID:         r.ID,
		PaymentID:        p.ID,
		Gateway:          p.Gateway,
		GatewayReference: p.GatewayReference,
		Amount:           r.Amount,
		Currency:         r.Currency,
	})
	cancel()

	fctx, cancelFinal := context.WithTimeout(ctx, finalizeTimeout)
	defer cancelFinal()

	if gerr != nil {
		code := FailureGatewayError
		if errors.Is(gerr, context.DeadlineExceeded) {
			code = FailureGatewayTimeout
		}
		failed, err := s.refunds.FailRefund(fctx, r.ID, code)
		if errors.Is(err, ErrStatusConflict) {
			return s.currentRefund(ctx, r.ID)
		}
		if err != nil {
			log.ErrorContext(ctx, "refund failure not recorded; refund left PENDING", slog.Any("error", err))
			return r, apperror.Unavailable("the refund outcome could not be recorded yet; retry with the same Idempotency-Key", err)
		}
		log.WarnContext(ctx, "refund failed at gateway", slog.String("failure_code", code), slog.Any("error", gerr))
		s.observer.RefundFinished(failed)
		return failed, nil
	}

	done, _, err := s.refunds.CompleteRefund(fctx, r.ID, res.Reference)
	if errors.Is(err, ErrStatusConflict) {
		return s.currentRefund(ctx, r.ID)
	}
	if err != nil {
		log.ErrorContext(ctx, "refund succeeded at gateway but was not recorded; refund left PENDING", slog.Any("error", err))
		return r, apperror.Unavailable("the refund outcome could not be recorded yet; retry with the same Idempotency-Key", err)
	}
	log.InfoContext(ctx, "refund succeeded", slog.Int64("amount", done.Amount), slog.String("gateway_reference", done.GatewayReference))
	s.observer.RefundFinished(done)
	return done, nil
}

func (s *Service) currentRefund(ctx context.Context, id uuid.UUID) (Refund, error) {
	r, err := s.refunds.GetRefund(ctx, id)
	if err != nil {
		return Refund{}, apperror.Internal(fmt.Errorf("reload refund: %w", err))
	}
	return r, nil
}

// Refunds lists a payment's refunds, oldest first.
func (s *Service) Refunds(ctx context.Context, paymentID uuid.UUID) ([]Refund, error) {
	if s.refunds == nil {
		return nil, nil
	}
	rs, err := s.refunds.ListRefunds(ctx, paymentID)
	if err != nil {
		return nil, apperror.Internal(fmt.Errorf("list refunds: %w", err))
	}
	return rs, nil
}
