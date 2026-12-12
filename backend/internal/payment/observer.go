package payment

// Observer receives payment outcomes, for metrics. Each method is called
// exactly once per outcome by the caller whose compare-and-set transition
// recorded it, so counts do not double when a payment is resumed or two
// requests race. Implementations must be fast and must not block.
type Observer interface {
	// PaymentFinished is called when a payment reaches SUCCESS or FAILED
	// (including payments blocked by fraud screening).
	PaymentFinished(p Payment)
	// FraudScreened is called once per screened payment, when its verdict
	// is acted on.
	FraudScreened(level string, blocked bool)
	// RefundFinished is called when a refund succeeds or fails.
	RefundFinished(r Refund)
}

// WithObserver reports outcomes to o.
func WithObserver(o Observer) Option { return func(s *Service) { s.observer = o } }

type nopObserver struct{}

func (nopObserver) PaymentFinished(Payment)    {}
func (nopObserver) FraudScreened(string, bool) {}
func (nopObserver) RefundFinished(Refund)      {}
