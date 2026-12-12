package payment

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
)

// Store persists payments. The PostgreSQL implementation lives in
// internal/payment/pgstore; tests use an in-memory fake.
type Store interface {
	// GetMerchant returns ErrMerchantNotFound if the merchant does not exist.
	GetMerchant(ctx context.Context, id string) (Merchant, error)

	// Create inserts a new PENDING payment together with its first audit row,
	// filling in server-assigned fields (timestamps, version). If a payment
	// already exists for p's (IdempotencyScope, IdempotencyKey) it returns
	// ErrDuplicateIdempotencyKey and inserts nothing.
	Create(ctx context.Context, p *Payment, reason string) error

	// FindByIdempotencyKey returns ErrNotFound if no payment has the key.
	FindByIdempotencyKey(ctx context.Context, scope, key string) (Payment, error)

	// ListStuck returns non-terminal payments not updated for at least
	// olderThan, oldest first.
	ListStuck(ctx context.Context, olderThan time.Duration, limit int) ([]Payment, error)

	// Transition atomically moves a payment from one status to another,
	// applying upd and appending an audit row. It is a compare-and-set: if the
	// payment is not currently in from, it returns ErrStatusConflict and
	// changes nothing. This is what makes concurrent workers safe; two
	// goroutines racing to finalise the same payment cannot both win.
	Transition(ctx context.Context, id uuid.UUID, from, to Status, upd Update, reason string) (Payment, error)

	// Get returns ErrNotFound if the payment does not exist.
	Get(ctx context.Context, id uuid.UUID) (Payment, error)

	// History returns the payment's status changes, oldest first.
	History(ctx context.Context, id uuid.UUID) ([]StatusChange, error)

	// Attempts returns the payment's gateway calls, oldest first.
	Attempts(ctx context.Context, id uuid.UUID) ([]Attempt, error)

	// List returns up to filter.Limit payments, newest first, plus whether
	// more exist.
	List(ctx context.Context, filter ListFilter) (Page, error)
}

// Update carries the fields a transition may set. Zero values are left
// unchanged.
type Update struct {
	FailureCode      string
	FailureMessage   string
	Gateway          string
	GatewayReference string
	// MarkProcessed stamps processed_at; set on entry to a terminal status.
	MarkProcessed bool
	// Fees is set on capture (transition to SUCCESS). The store books the
	// capture in the ledger in the same transaction.
	Fees *Fees
	// Attempts are the gateway calls behind this transition, recorded in the
	// same transaction.
	Attempts []Attempt
}

// Fees are the fees recorded on capture.
type Fees struct {
	Gateway  int64
	Platform int64
}

// Page is one page of List results.
type Page struct {
	Payments []Payment
	// Next is the cursor for the following page, or nil on the last page.
	Next *Cursor
}

// Store errors.
var (
	ErrNotFound         = errors.New("payment not found")
	ErrMerchantNotFound = errors.New("merchant not found")
	ErrStatusConflict   = errors.New("payment is not in the expected status")
	// ErrDuplicateIdempotencyKey means a payment already exists for the key.
	ErrDuplicateIdempotencyKey = errors.New("payment already exists for this idempotency key")
)

// Cursor is a keyset-pagination position: the (created_at, id) of the last
// payment on the previous page.
//
// Keyset pagination is used instead of OFFSET because OFFSET gets slower the
// deeper you page (the database still reads and discards the skipped rows)
// and returns duplicates or gaps when new payments arrive between page loads,
// which on a busy payment system is all the time.
type Cursor struct {
	CreatedAt time.Time `json:"t"`
	ID        uuid.UUID `json:"id"`
}

// Encode returns the cursor as an opaque URL-safe string.
func (c Cursor) Encode() string {
	b, _ := json.Marshal(c) // cannot fail: fixed, marshalable fields
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeCursor parses a cursor produced by Encode.
func DecodeCursor(s string) (*Cursor, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, errors.New("malformed cursor")
	}
	var c Cursor
	if err := json.Unmarshal(b, &c); err != nil || c.ID == uuid.Nil || c.CreatedAt.IsZero() {
		return nil, errors.New("malformed cursor")
	}
	return &c, nil
}
