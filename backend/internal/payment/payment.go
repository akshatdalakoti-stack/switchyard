// Package payment is the payment processing engine: the payment model, its
// state machine, input validation and the Service that orchestrates a charge.
//
// The package depends only on interfaces (Store, Processor) for persistence
// and gateway calls. It does not import Gin, net/http or pgx, so its rules can
// be unit-tested without a database or a web server.
package payment

import (
	"time"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/paymethod"
)

// Status is the lifecycle state of a payment.
type Status string

const (
	// StatusPending: accepted and persisted, not yet sent to a gateway.
	StatusPending Status = "PENDING"
	// StatusProcessing: submitted to a gateway, outcome not yet known.
	StatusProcessing Status = "PROCESSING"
	// StatusSuccess: the gateway captured the funds.
	StatusSuccess Status = "SUCCESS"
	// StatusFailed: declined, blocked or failed technically. Terminal.
	StatusFailed Status = "FAILED"
	// StatusPartiallyRefunded: captured, and part of the amount refunded.
	StatusPartiallyRefunded Status = "PARTIALLY_REFUNDED"
	// StatusRefunded: captured, then refunded in full. Terminal.
	StatusRefunded Status = "REFUNDED"
)

// Statuses lists every status in lifecycle order.
var Statuses = []Status{StatusPending, StatusProcessing, StatusSuccess, StatusFailed, StatusPartiallyRefunded, StatusRefunded}

// transitions is the state machine. Anything not listed is illegal; in
// particular a terminal payment can never move back to PROCESSING, which
// would allow a second charge.
var transitions = map[Status][]Status{
	StatusPending:    {StatusProcessing, StatusFailed}, // FAILED: rejected before reaching a gateway (e.g. fraud)
	StatusProcessing: {StatusSuccess, StatusFailed},
	// Refunds. PARTIALLY_REFUNDED -> PARTIALLY_REFUNDED is a second partial
	// refund that still leaves money unrefunded.
	StatusSuccess:           {StatusPartiallyRefunded, StatusRefunded},
	StatusPartiallyRefunded: {StatusPartiallyRefunded, StatusRefunded},
	StatusFailed:            {},
	StatusRefunded:          {},
}

// Valid reports whether s is a known status.
func (s Status) Valid() bool {
	_, ok := transitions[s]
	return ok
}

// CanTransitionTo reports whether the state machine allows s → next.
func (s Status) CanTransitionTo(next Status) bool {
	for _, allowed := range transitions[s] {
		if allowed == next {
			return true
		}
	}
	return false
}

// Terminal reports whether no further transitions are possible.
func (s Status) Terminal() bool {
	return s.Valid() && len(transitions[s]) == 0
}

// InFlight reports whether the charge itself is still unresolved (PENDING or
// PROCESSING). Everything else has a known charge outcome.
func (s Status) InFlight() bool {
	return s == StatusPending || s == StatusProcessing
}

// Captured reports whether funds were captured (whether or not they have
// since been refunded). Captured payments have a capture journal.
func (s Status) Captured() bool {
	return s == StatusSuccess || s == StatusPartiallyRefunded || s == StatusRefunded
}

// Refundable reports whether a refund may be requested in this status.
func (s Status) Refundable() bool {
	return s == StatusSuccess || s == StatusPartiallyRefunded
}

// Failure codes set by the engine itself (gateway declines carry the issuer's
// code, e.g. "insufficient_funds").
const (
	FailureGatewayTimeout = "gateway_timeout"
	FailureGatewayError   = "gateway_error"
)

// Method is the instrument used to pay. Only the simulated token is stored.
type Method struct {
	Type  paymethod.Type `json:"type"`
	Token string         `json:"token"`
	// Brand is derived from the token catalogue, not stored.
	Brand string `json:"brand,omitempty"`
}

// Payment is a single payment transaction.
type Payment struct {
	ID         uuid.UUID
	MerchantID string
	CustomerID string

	// Amount is in minor units of Currency (cents for USD, yen for JPY).
	Amount   int64
	Currency string
	Method   Method

	Status         Status
	FailureCode    string
	FailureMessage string

	Gateway          string
	GatewayReference string

	// Fees in minor units, set when the payment is captured: what the gateway
	// charged the platform, and what the platform charges the merchant.
	GatewayFee  int64
	PlatformFee int64
	// RefundedAmount is the total of succeeded refunds.
	RefundedAmount int64

	Description string
	Metadata    map[string]string

	// IdempotencyKey is the client key the payment was created under. Payments
	// are unique per (IdempotencyScope, IdempotencyKey) in the database.
	IdempotencyScope string
	IdempotencyKey   string
	// CreatedBy is the user who created the payment (nil for legacy rows).
	CreatedBy *uuid.UUID

	Version     int
	CreatedAt   time.Time
	UpdatedAt   time.Time
	ProcessedAt *time.Time
}

// Merchant is the account a payment is collected for.
type Merchant struct {
	ID     string
	Name   string
	Active bool
}

// StatusChange is one row of a payment's audit trail.
type StatusChange struct {
	From      *Status   `json:"from"`
	To        Status    `json:"to"`
	Reason    string    `json:"reason"`
	CreatedAt time.Time `json:"created_at"`
}
