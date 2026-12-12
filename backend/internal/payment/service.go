package payment

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/fees"
	"github.com/akshatdalakoti-stack/switchyard/internal/logger"
)

// finalizeTimeout bounds the database write that records a charge outcome.
const finalizeTimeout = 5 * time.Second

// Service is the payment engine. It is safe for concurrent use: it holds no
// mutable state, and all coordination between concurrent requests happens in
// the database through compare-and-set status transitions and the unique
// idempotency key on each payment.
type Service struct {
	store          Store
	refunds        RefundStore
	fraud          FraudScreener
	processor      Processor
	gatewayTimeout time.Duration
	pricing        fees.Schedule
	observer       Observer
	newID          func() (uuid.UUID, error)
}

// DefaultPricing is the platform's merchant pricing: 2.9% + 30 minor units.
var DefaultPricing = fees.Schedule{BasisPoints: 290, Fixed: 30}

// Option configures a Service.
type Option func(*Service)

// WithRefunds enables refunds, persisted in rs.
func WithRefunds(rs RefundStore) Option { return func(s *Service) { s.refunds = rs } }

// WithPricing sets the fee charged to merchants on each capture.
func WithPricing(p fees.Schedule) Option { return func(s *Service) { s.pricing = p } }

// NewService builds a Service. gatewayTimeout bounds each gateway call.
func NewService(store Store, processor Processor, gatewayTimeout time.Duration, opts ...Option) *Service {
	s := &Service{
		store:          store,
		processor:      processor,
		gatewayTimeout: gatewayTimeout,
		pricing:        DefaultPricing,
		observer:       nopObserver{},
		newID:          uuid.NewV7,
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Create validates, persists and processes a payment, returning it in its
// final state (SUCCESS or FAILED), or in PROCESSING if another worker owns
// the outcome right now.
//
// Lifecycle:
//
//	validate → INSERT (PENDING) → CAS PENDING→PROCESSING → gateway charge
//	         → CAS PROCESSING→SUCCESS|FAILED
//
// Each arrow that touches the database is its own short transaction. No
// transaction or connection is held while waiting on the gateway.
//
// If a payment already exists for the input's idempotency key (a retry whose
// cached response was lost or expired, or a takeover after a crash), Create
// does not insert a second payment: it resumes the existing one.
func (s *Service) Create(ctx context.Context, in CreateInput) (Payment, error) {
	in.Normalize()
	if errs := in.Validate(); len(errs) > 0 {
		return Payment{}, apperror.Validation(errs...)
	}

	merchant, err := s.store.GetMerchant(ctx, in.MerchantID)
	switch {
	case errors.Is(err, ErrMerchantNotFound):
		return Payment{}, apperror.Validation(apperror.FieldError{Field: "merchant_id", Issue: "unknown merchant"})
	case err != nil:
		return Payment{}, apperror.Internal(fmt.Errorf("load merchant: %w", err))
	case !merchant.Active:
		return Payment{}, apperror.Validation(apperror.FieldError{Field: "merchant_id", Issue: "merchant is suspended and cannot accept payments"})
	}

	id, err := s.newID()
	if err != nil {
		return Payment{}, apperror.Internal(fmt.Errorf("generate payment id: %w", err))
	}

	metadata := in.Metadata
	if metadata == nil {
		metadata = map[string]string{}
	}
	p := &Payment{
		ID:               id,
		MerchantID:       in.MerchantID,
		CustomerID:       in.CustomerID,
		Amount:           in.Amount,
		Currency:         in.Currency,
		Method:           Method{Type: in.MethodType, Token: in.Token},
		Status:           StatusPending,
		Description:      in.Description,
		Metadata:         metadata,
		IdempotencyScope: in.IdempotencyScope,
		IdempotencyKey:   in.IdempotencyKey,
	}
	if in.CreatedBy != uuid.Nil {
		by := in.CreatedBy
		p.CreatedBy = &by
	}

	// From the moment the INSERT may have happened, the payment must reach a
	// terminal state even if the client disconnects. WithoutCancel keeps
	// request-scoped values (request ID, logger) but drops the client's
	// cancellation.
	ctx = context.WithoutCancel(ctx)

	err = s.store.Create(ctx, p, "payment created")
	if errors.Is(err, ErrDuplicateIdempotencyKey) {
		existing, ferr := s.store.FindByIdempotencyKey(ctx, in.IdempotencyScope, in.IdempotencyKey)
		if ferr != nil {
			return Payment{}, apperror.Internal(fmt.Errorf("load payment for duplicate key: %w", ferr))
		}
		s.log(ctx, existing.ID).InfoContext(ctx, "duplicate idempotency key; resuming existing payment",
			slog.String("status", string(existing.Status)))
		return s.Resume(ctx, existing)
	}
	if err != nil {
		return Payment{}, apperror.Internal(fmt.Errorf("insert payment: %w", err))
	}

	log := s.log(ctx, p.ID)
	log.InfoContext(ctx, "payment created",
		slog.String("merchant_id", p.MerchantID),
		slog.Int64("amount", p.Amount),
		slog.String("currency", p.Currency),
	)
	return s.process(ctx, *p, log)
}

// Resume drives an existing payment towards a terminal state, wherever it
// stopped. It is safe to call concurrently and repeatedly:
//
//   - PENDING: the CAS to PROCESSING lets exactly one caller proceed.
//   - PROCESSING: the charge is re-sent with the payment ID as the gateway's
//     idempotency key, so a capture that already happened is reported back
//     instead of repeated; the final CAS lets exactly one caller record it.
//   - SUCCESS/FAILED: returned as is.
func (s *Service) Resume(ctx context.Context, p Payment) (Payment, error) {
	ctx = context.WithoutCancel(ctx)
	log := s.log(ctx, p.ID)
	switch p.Status {
	case StatusPending:
		return s.process(ctx, p, log)
	case StatusProcessing:
		return s.chargeAndFinalize(ctx, p, log)
	default:
		return p, nil
	}
}

func (s *Service) process(ctx context.Context, p Payment, log *slog.Logger) (Payment, error) {
	// Fraud screening happens before anything is sent to a gateway, and here
	// rather than in Create so that a payment resumed after a crash is
	// screened too (getting its original, stored verdict).
	var verdict *FraudVerdict
	if s.fraud != nil {
		v, err := s.fraud.Screen(ctx, p)
		if err != nil {
			// Neither fail open (charge unscreened) nor fail closed (decline
			// a possibly good payment): leave it PENDING. The client's retry
			// or the recovery worker screens it again once the store is back.
			log.ErrorContext(ctx, "fraud screening failed; payment left PENDING", slog.Any("error", err))
			return p, apperror.Unavailable("fraud screening is temporarily unavailable; retry with the same Idempotency-Key", err)
		}
		if v.Block {
			blocked, err := s.store.Transition(ctx, p.ID, StatusPending, StatusFailed, Update{
				FailureCode:    FailureFraudBlocked,
				FailureMessage: v.Summary,
				MarkProcessed:  true,
			}, "blocked by fraud screening")
			if errors.Is(err, ErrStatusConflict) {
				return s.current(ctx, p.ID)
			}
			if err != nil {
				return p, apperror.Internal(fmt.Errorf("block payment: %w", err))
			}
			log.WarnContext(ctx, "payment blocked by fraud screening",
				slog.Int("risk_score", v.Score), slog.String("risk_level", v.Level))
			s.observer.FraudScreened(v.Level, true)
			s.observer.PaymentFinished(blocked)
			return blocked, nil
		}
		if v.Level != "LOW" {
			log.InfoContext(ctx, "payment flagged for review",
				slog.Int("risk_score", v.Score), slog.String("risk_level", v.Level))
		}
		verdict = &v
	}

	moved, err := s.store.Transition(ctx, p.ID, StatusPending, StatusProcessing, Update{}, "submitted to gateway")
	if errors.Is(err, ErrStatusConflict) {
		// Someone else is already processing it; report its current state.
		return s.current(ctx, p.ID)
	}
	if err != nil {
		return p, apperror.Internal(fmt.Errorf("mark processing: %w", err))
	}
	if verdict != nil {
		s.observer.FraudScreened(verdict.Level, false)
	}
	return s.chargeAndFinalize(ctx, moved, log)
}

func (s *Service) chargeAndFinalize(ctx context.Context, p Payment, log *slog.Logger) (Payment, error) {
	chargeCtx, cancel := context.WithTimeout(ctx, s.gatewayTimeout)
	start := time.Now()
	res, chargeErr := s.processor.Charge(chargeCtx, ChargeRequest{
		PaymentID:  p.ID,
		MerchantID: p.MerchantID,
		Amount:     p.Amount,
		Currency:   p.Currency,
		MethodType: p.Method.Type,
		Token:      p.Method.Token,
	})
	cancel()
	latency := time.Since(start)

	to, upd, reason := s.outcome(p, res, chargeErr)
	upd.Attempts = res.Attempts
	if len(upd.Attempts) == 0 && res.Gateway != "" {
		// A plain (non-routing) processor reports no attempts; record its
		// single call so every payment has an attempt history.
		upd.Attempts = []Attempt{singleAttempt(res, chargeErr, start, latency)}
	}

	finalCtx, cancelFinal := context.WithTimeout(ctx, finalizeTimeout)
	defer cancelFinal()
	final, err := s.store.Transition(finalCtx, p.ID, StatusProcessing, to, upd, reason)
	if errors.Is(err, ErrStatusConflict) {
		// A concurrent resumer recorded the outcome first.
		return s.current(ctx, p.ID)
	}
	if err != nil {
		// The gateway answered but the outcome could not be recorded. The
		// payment stays PROCESSING; the recovery worker (or the client's
		// retry with the same idempotency key) resumes it later.
		log.ErrorContext(ctx, "payment outcome not recorded; payment left in PROCESSING",
			slog.String("intended_status", string(to)), slog.Any("error", err))
		return p, apperror.Unavailable("the payment outcome could not be recorded yet; retry with the same Idempotency-Key or retrieve the payment later", err)
	}

	s.observer.PaymentFinished(final)
	log.InfoContext(ctx, "payment processed",
		slog.String("status", string(final.Status)),
		slog.String("gateway", final.Gateway),
		slog.String("failure_code", final.FailureCode),
		slog.Float64("gateway_latency_ms", float64(latency.Microseconds())/1000),
	)
	return final, nil
}

func (s *Service) current(ctx context.Context, id uuid.UUID) (Payment, error) {
	p, err := s.store.Get(ctx, id)
	if err != nil {
		return Payment{}, apperror.Internal(fmt.Errorf("reload payment: %w", err))
	}
	return p, nil
}

func (s *Service) log(ctx context.Context, id uuid.UUID) *slog.Logger {
	return logger.FromContext(ctx).With(slog.String("payment_id", id.String()))
}

// outcome maps a gateway response to the payment's terminal status.
func (s *Service) outcome(p Payment, res ChargeResult, chargeErr error) (Status, Update, string) {
	switch {
	case chargeErr != nil && errors.Is(chargeErr, context.DeadlineExceeded):
		return StatusFailed, Update{
			FailureCode:    FailureGatewayTimeout,
			FailureMessage: fmt.Sprintf("gateway did not respond within %s", s.gatewayTimeout),
			Gateway:        res.Gateway,
			MarkProcessed:  true,
		}, "gateway timeout"

	case chargeErr != nil:
		return StatusFailed, Update{
			FailureCode:    FailureGatewayError,
			FailureMessage: "gateway returned a processing error",
			Gateway:        res.Gateway,
			MarkProcessed:  true,
		}, "gateway error: " + chargeErr.Error()

	case !res.Approved:
		return StatusFailed, Update{
			FailureCode:    res.DeclineCode,
			FailureMessage: res.DeclineMessage,
			Gateway:        res.Gateway,
			MarkProcessed:  true,
		}, "declined by issuer: " + res.DeclineCode

	default:
		gatewayFee := min(max(res.Fee, 0), p.Amount)
		return StatusSuccess, Update{
			Gateway:          res.Gateway,
			GatewayReference: res.Reference,
			MarkProcessed:    true,
			Fees:             &Fees{Gateway: gatewayFee, Platform: s.pricing.Fee(p.Amount)},
		}, "captured by " + res.Gateway
	}
}

func singleAttempt(res ChargeResult, err error, start time.Time, latency time.Duration) Attempt {
	a := Attempt{Gateway: res.Gateway, LatencyMS: latency.Milliseconds(), StartedAt: start.UTC()}
	switch {
	case err != nil && errors.Is(err, context.DeadlineExceeded):
		a.Outcome, a.Error = AttemptTimeout, err.Error()
	case err != nil:
		a.Outcome, a.Error = AttemptError, err.Error()
	case res.Approved:
		a.Outcome = AttemptApproved
	default:
		a.Outcome, a.Error = AttemptDeclined, res.DeclineCode
	}
	return a
}

// Attempts returns a payment's gateway calls.
func (s *Service) Attempts(ctx context.Context, id uuid.UUID) ([]Attempt, error) {
	a, err := s.store.Attempts(ctx, id)
	if err != nil {
		return nil, apperror.Internal(fmt.Errorf("payment attempts: %w", err))
	}
	return a, nil
}

// Get returns one payment.
func (s *Service) Get(ctx context.Context, id uuid.UUID) (Payment, error) {
	p, err := s.store.Get(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return Payment{}, apperror.NotFound("payment")
	}
	if err != nil {
		return Payment{}, apperror.Internal(fmt.Errorf("get payment: %w", err))
	}
	return p, nil
}

// History returns a payment's audit trail.
func (s *Service) History(ctx context.Context, id uuid.UUID) ([]StatusChange, error) {
	h, err := s.store.History(ctx, id)
	if err != nil {
		return nil, apperror.Internal(fmt.Errorf("payment history: %w", err))
	}
	return h, nil
}

// List returns one page of transaction history.
func (s *Service) List(ctx context.Context, f ListFilter) (Page, error) {
	if errs := f.Validate(); len(errs) > 0 {
		return Page{}, apperror.Validation(errs...)
	}
	page, err := s.store.List(ctx, f)
	if err != nil {
		return Page{}, apperror.Internal(fmt.Errorf("list payments: %w", err))
	}
	return page, nil
}
