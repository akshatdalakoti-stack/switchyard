package fraud

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
)

// AssessmentStore is the persistence the Screener needs. *Store implements
// it; tests use a fake.
type AssessmentStore interface {
	Features(ctx context.Context, in Input) (Features, error)
	Save(ctx context.Context, a Assessment) (Assessment, error)
	Get(ctx context.Context, paymentID uuid.UUID) (Assessment, error)
}

// Screener connects the engine to the payment flow. It implements
// payment.FraudScreener.
//
// Screening is idempotent per payment: the first call computes and stores
// the assessment; every later call (a retry, a resumed payment after a
// crash) returns the stored decision unchanged. Re-scoring would be wrong,
// because the customer's history has moved on since, and could let a
// previously blocked payment through.
type Screener struct {
	store  AssessmentStore
	engine *Engine
}

// NewScreener returns a Screener.
func NewScreener(store AssessmentStore, engine *Engine) *Screener {
	return &Screener{store: store, engine: engine}
}

var _ payment.FraudScreener = (*Screener)(nil)

// Screen implements payment.FraudScreener.
func (s *Screener) Screen(ctx context.Context, p payment.Payment) (payment.FraudVerdict, error) {
	a, err := s.store.Get(ctx, p.ID)
	if errors.Is(err, ErrNotFound) {
		in := Input{
			PaymentID: p.ID, CustomerID: p.CustomerID, MerchantID: p.MerchantID,
			Amount: p.Amount, Currency: p.Currency, Token: p.Method.Token,
		}
		f, ferr := s.store.Features(ctx, in)
		if ferr != nil {
			return payment.FraudVerdict{}, ferr
		}
		a, err = s.store.Save(ctx, s.engine.Assess(in, f))
	}
	if err != nil {
		return payment.FraudVerdict{}, err
	}
	return payment.FraudVerdict{
		Block:   a.Decision == Block,
		Score:   a.Score,
		Level:   string(a.Level),
		Summary: a.Summary(),
	}, nil
}
