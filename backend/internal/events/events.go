// Package events implements GoPayCore's event-driven side: the
// transactional outbox, the relay that publishes it to Kafka, and Kafka
// consumers.
//
//	business transaction ──INSERT──▶ outbox_events ──relay──▶ Kafka ──▶ consumers
//	(same DB transaction)                (at-least-once, ordered per payment)
//
// The package does not import the payment or fraud packages: producers
// build payloads from their own types and call Enqueue inside their
// transaction.
package events

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Type is an event type.
type Type string

const (
	PaymentCreated   Type = "PaymentCreated"
	PaymentProcessed Type = "PaymentProcessed"
	PaymentFailed    Type = "PaymentFailed"
	FraudDetected    Type = "FraudDetected"
	PaymentRefunded  Type = "PaymentRefunded"
)

// Types lists every event type.
var Types = []Type{PaymentCreated, PaymentProcessed, PaymentFailed, FraudDetected, PaymentRefunded}

// SchemaVersion is bumped on breaking payload changes; consumers branch on it.
const SchemaVersion = 1

// Envelope is the wire format of every event. The Kafka message key is
// AggregateID (the payment ID), so all events for one payment land on the
// same partition, in order.
type Envelope struct {
	ID          uuid.UUID       `json:"id"`
	Type        Type            `json:"type"`
	Version     int             `json:"version"`
	OccurredAt  time.Time       `json:"occurred_at"`
	AggregateID uuid.UUID       `json:"aggregate_id"`
	Data        json.RawMessage `json:"data"`
}

// New builds an envelope with a fresh time-ordered ID.
func New(t Type, aggregateID uuid.UUID, data any) (Envelope, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return Envelope{}, fmt.Errorf("events: marshal %s: %w", t, err)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Envelope{}, err
	}
	return Envelope{ID: id, Type: t, Version: SchemaVersion, OccurredAt: time.Now().UTC(), AggregateID: aggregateID, Data: raw}, nil
}

// ErrMalformed is returned by Decode for messages that are not valid
// envelopes. Such messages can never be processed and go to the DLQ.
var ErrMalformed = errors.New("events: malformed event")

// Decode parses and validates an envelope.
func Decode(b []byte) (Envelope, error) {
	var e Envelope
	if err := json.Unmarshal(b, &e); err != nil {
		return Envelope{}, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	known := false
	for _, t := range Types {
		known = known || e.Type == t
	}
	switch {
	case e.ID == uuid.Nil, e.AggregateID == uuid.Nil, e.OccurredAt.IsZero():
		return Envelope{}, fmt.Errorf("%w: missing required fields", ErrMalformed)
	case len(bytes.TrimSpace(e.Data)) == 0 || bytes.TrimSpace(e.Data)[0] != '{':
		// "data": null decodes to the 4 bytes `null`, which is not empty;
		// every payload is a JSON object, so require one.
		return Envelope{}, fmt.Errorf("%w: data must be a JSON object", ErrMalformed)
	case !known:
		return Envelope{}, fmt.Errorf("%w: unknown type %q", ErrMalformed, e.Type)
	case e.Version != SchemaVersion:
		return Envelope{}, fmt.Errorf("%w: unsupported version %d", ErrMalformed, e.Version)
	}
	return e, nil
}

// Enqueue writes an event to the outbox inside the caller's transaction, so
// the event exists if and only if the state change it describes commits.
func Enqueue(ctx context.Context, tx pgx.Tx, t Type, aggregateID uuid.UUID, data any) error {
	e, err := New(t, aggregateID, data)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO outbox_events (id, event_type, aggregate_id, payload) VALUES ($1, $2, $3, $4)`,
		e.ID, string(e.Type), e.AggregateID, payload); err != nil {
		return fmt.Errorf("events: enqueue %s: %w", t, err)
	}
	return nil
}

// Payloads. They carry everything a consumer needs, so consumers never have
// to call back into the API (which would couple them to its availability).

// PaymentData is the payload of PaymentCreated, PaymentProcessed and
// PaymentFailed.
type PaymentData struct {
	PaymentID        uuid.UUID `json:"payment_id"`
	MerchantID       string    `json:"merchant_id"`
	CustomerID       string    `json:"customer_id"`
	Amount           int64     `json:"amount"`
	Currency         string    `json:"currency"`
	MethodType       string    `json:"method_type"`
	Status           string    `json:"status"`
	Gateway          string    `json:"gateway,omitempty"`
	GatewayReference string    `json:"gateway_reference,omitempty"`
	GatewayFee       int64     `json:"gateway_fee,omitempty"`
	PlatformFee      int64     `json:"platform_fee,omitempty"`
	FailureCode      string    `json:"failure_code,omitempty"`
	FailureMessage   string    `json:"failure_message,omitempty"`
}

// FraudData is the payload of FraudDetected (MEDIUM and HIGH risk only).
type FraudData struct {
	PaymentID  uuid.UUID `json:"payment_id"`
	MerchantID string    `json:"merchant_id,omitempty"`
	CustomerID string    `json:"customer_id,omitempty"`
	Score      int       `json:"score"`
	Level      string    `json:"level"`
	Decision   string    `json:"decision"`
	Rules      []string  `json:"rules"`
}

// RefundData is the payload of PaymentRefunded.
type RefundData struct {
	RefundID      uuid.UUID `json:"refund_id"`
	PaymentID     uuid.UUID `json:"payment_id"`
	MerchantID    string    `json:"merchant_id"`
	Amount        int64     `json:"amount"`
	Currency      string    `json:"currency"`
	RefundedTotal int64     `json:"refunded_total"`
	PaymentStatus string    `json:"payment_status"`
	Gateway       string    `json:"gateway"`
	GatewayRef    string    `json:"gateway_reference"`
}
