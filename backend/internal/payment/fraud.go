package payment

import "context"

// FraudScreener decides whether a payment may be sent to a gateway. The
// fraud package implements it; the payment engine only knows this interface.
//
// Screen must be idempotent per payment: once a payment has been assessed,
// every later call returns the same verdict. Payments that are resumed after
// a crash are screened again, and must get the original decision, not a
// fresh one computed against newer history.
type FraudScreener interface {
	Screen(ctx context.Context, p Payment) (FraudVerdict, error)
}

// FraudVerdict is the outcome of screening.
type FraudVerdict struct {
	// Block means the payment must not be charged.
	Block   bool
	Score   int
	Level   string
	Summary string
}

// FailureFraudBlocked is the failure code of a payment blocked by screening.
const FailureFraudBlocked = "fraud_blocked"

// WithFraudScreening screens every payment before it is charged.
func WithFraudScreening(fs FraudScreener) Option { return func(s *Service) { s.fraud = fs } }
