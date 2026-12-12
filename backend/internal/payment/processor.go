package payment

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/paymethod"
)

// Processor charges a payment through a payment gateway.
//
// A single gateway simulator implements it, and so does routing.Router,
// which chooses among several gateways and fails over between them. The
// Service only knows this interface.
type Processor interface {
	Charge(ctx context.Context, req ChargeRequest) (ChargeResult, error)
	// Refund returns funds for a captured payment through the gateway that
	// captured it. The refund ID is the gateway idempotency key, so a retried
	// refund cannot return money twice.
	Refund(ctx context.Context, req RefundRequest) (RefundResult, error)
}

// RefundRequest asks a gateway to refund part or all of a capture.
type RefundRequest struct {
	RefundID         uuid.UUID
	PaymentID        uuid.UUID
	Gateway          string
	GatewayReference string
	Amount           int64
	Currency         string
}

// RefundResult is a successful gateway refund.
type RefundResult struct {
	Gateway   string
	Reference string
}

// ChargeRequest is what a gateway needs to attempt a charge. The payment ID
// doubles as the gateway-side idempotency key, so a retried charge for the
// same payment cannot capture funds twice at the gateway.
type ChargeRequest struct {
	PaymentID  uuid.UUID
	MerchantID string
	Amount     int64
	Currency   string
	MethodType paymethod.Type
	Token      string
}

// ChargeResult is the gateway's business answer.
//
// The error return of Charge and a decline are deliberately different things:
//
//   - Approved=false is a definitive "no" from the issuer (insufficient funds,
//     expired card). The payment fails and must not be retried elsewhere.
//   - A non-nil error is a technical failure (timeout, 5xx). The outcome is
//     "the charge did not go through"; a router may try another gateway.
type ChargeResult struct {
	Approved bool
	// Gateway is the name of the gateway that answered.
	Gateway string
	// Reference is the gateway's transaction ID (set when approved).
	Reference string
	// Fee is what the gateway charges the platform for the capture, in minor
	// units (set when approved).
	Fee            int64
	DeclineCode    string
	DeclineMessage string
	// Attempts lists every gateway tried, in order (a router may fail over
	// from one gateway to another). Returned on errors too.
	Attempts []Attempt
}

// AttemptOutcome is what happened on one gateway call.
type AttemptOutcome string

const (
	AttemptApproved AttemptOutcome = "approved"
	AttemptDeclined AttemptOutcome = "declined"
	AttemptError    AttemptOutcome = "error"
	AttemptTimeout  AttemptOutcome = "timeout"
)

// Attempt is one gateway call made for a payment.
type Attempt struct {
	Gateway   string         `json:"gateway"`
	Outcome   AttemptOutcome `json:"outcome"`
	LatencyMS int64          `json:"latency_ms"`
	Error     string         `json:"error,omitempty"`
	StartedAt time.Time      `json:"started_at"`
}
