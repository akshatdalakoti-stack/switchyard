package payment

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/paymethod"
)

// CreateInput is a request to create and process a payment.
type CreateInput struct {
	MerchantID  string
	CustomerID  string
	Amount      int64
	Currency    string
	MethodType  paymethod.Type
	Token       string
	Description string
	Metadata    map[string]string

	// IdempotencyScope and IdempotencyKey identify the client's logical
	// operation; a second Create with the same pair returns the first
	// payment instead of creating another. Both are required.
	IdempotencyScope string
	IdempotencyKey   string
	// CreatedBy is the authenticated user creating the payment.
	CreatedBy uuid.UUID
}

const (
	maxDescriptionLen = 500
	maxMetadataKeys   = 20
	maxMetadataKeyLen = 40
	maxMetadataValLen = 500
)

var (
	merchantIDPattern  = regexp.MustCompile(`^mch_[a-z0-9_]{3,40}$`)
	customerIDPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{3,64}$`)
	metadataKeyPattern = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)
)

// Normalize trims whitespace and upper-cases codes in place, so validation
// and storage see canonical values.
func (in *CreateInput) Normalize() {
	in.MerchantID = strings.TrimSpace(in.MerchantID)
	in.CustomerID = strings.TrimSpace(in.CustomerID)
	in.Currency = strings.ToUpper(strings.TrimSpace(in.Currency))
	in.MethodType = paymethod.Type(strings.ToUpper(strings.TrimSpace(string(in.MethodType))))
	in.Token = strings.TrimSpace(in.Token)
	in.Description = strings.TrimSpace(in.Description)
}

// Validate checks every field and returns all problems at once, so a client
// can fix a request in one round trip. It returns nil when the input is valid.
func (in CreateInput) Validate() []apperror.FieldError {
	var errs []apperror.FieldError
	add := func(field, format string, args ...any) {
		errs = append(errs, apperror.FieldError{Field: field, Issue: fmt.Sprintf(format, args...)})
	}

	if in.IdempotencyScope == "" || in.IdempotencyKey == "" || len(in.IdempotencyKey) > 255 {
		add("idempotency_key", "is required (send the Idempotency-Key header)")
	}
	if !merchantIDPattern.MatchString(in.MerchantID) {
		add("merchant_id", "must look like mch_<lowercase letters, digits, underscores>")
	}
	if !customerIDPattern.MatchString(in.CustomerID) {
		add("customer_id", "must be 3-64 characters of letters, digits, '_' or '-'")
	}

	cur, knownCurrency := Currencies[in.Currency]
	if !knownCurrency {
		add("currency", "unsupported currency %q (supported: USD, EUR, GBP, INR, JPY, SGD)", in.Currency)
	}
	switch {
	case in.Amount <= 0:
		add("amount", "must be a positive integer in minor units (e.g. 2599 for 25.99)")
	case knownCurrency && in.Amount > cur.MaxAmount:
		add("amount", "must not exceed %d minor units for %s", cur.MaxAmount, cur.Code)
	}

	errs = append(errs, validateMethod(in.MethodType, in.Token)...)

	if utf8.RuneCountInString(in.Description) > maxDescriptionLen {
		add("description", "must be at most %d characters", maxDescriptionLen)
	}
	if paymethod.ContainsCardNumber(in.Description) {
		add("description", "must not contain a card number")
	}

	if len(in.Metadata) > maxMetadataKeys {
		add("metadata", "must have at most %d keys", maxMetadataKeys)
	}
	// Sorted so the error list is deterministic (map order is random).
	for _, k := range slices.Sorted(maps.Keys(in.Metadata)) {
		v := in.Metadata[k]
		if len(k) == 0 || len(k) > maxMetadataKeyLen || !metadataKeyPattern.MatchString(k) {
			add("metadata", "key %q must be 1-%d characters of letters, digits, '_', '.', '-'", truncate(k, 50), maxMetadataKeyLen)
		}
		if utf8.RuneCountInString(v) > maxMetadataValLen {
			add("metadata."+k, "value must be at most %d characters", maxMetadataValLen)
		}
		if paymethod.ContainsCardNumber(v) {
			add("metadata."+k, "must not contain a card number")
		}
	}

	return errs
}

func validateMethod(t paymethod.Type, token string) []apperror.FieldError {
	var errs []apperror.FieldError

	if !t.Valid() {
		errs = append(errs, apperror.FieldError{Field: "payment_method.type", Issue: "must be one of CARD, UPI, WALLET, BANK_TRANSFER"})
	}

	switch {
	case token == "":
		errs = append(errs, apperror.FieldError{Field: "payment_method.token", Issue: "is required"})
	case paymethod.LooksLikeCardNumber(token):
		// Never echo the value back: it may be a real card number.
		errs = append(errs, apperror.FieldError{
			Field: "payment_method.token",
			Issue: "raw card numbers are not accepted; send a payment token (see GET /api/v1/payment-methods)",
		})
	default:
		inst, ok := paymethod.Lookup(token)
		switch {
		case !ok:
			errs = append(errs, apperror.FieldError{Field: "payment_method.token", Issue: "unknown payment token (see GET /api/v1/payment-methods)"})
		case t.Valid() && inst.Type != t:
			errs = append(errs, apperror.FieldError{
				Field: "payment_method.token",
				Issue: fmt.Sprintf("token is a %s instrument, not %s", inst.Type, t),
			})
		}
	}
	return errs
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// ListFilter narrows a transaction-history query. Zero values mean "no
// filter".
type ListFilter struct {
	MerchantID  string
	CustomerID  string
	Statuses    []Status
	Currency    string
	MinAmount   int64
	MaxAmount   int64
	CreatedFrom time.Time
	CreatedTo   time.Time
	// Query matches a payment ID exactly, or a customer ID / description
	// substring.
	Query string
	Limit int
	// After is the keyset cursor: return payments strictly older than it.
	After *Cursor
}

// Pagination bounds.
const (
	DefaultPageSize = 25
	MaxPageSize     = 100
)

// Validate checks the filter and applies defaults.
func (f *ListFilter) Validate() []apperror.FieldError {
	var errs []apperror.FieldError

	if f.Limit == 0 {
		f.Limit = DefaultPageSize
	}
	if f.Limit < 1 || f.Limit > MaxPageSize {
		errs = append(errs, apperror.FieldError{Field: "limit", Issue: fmt.Sprintf("must be between 1 and %d", MaxPageSize)})
	}
	for _, s := range f.Statuses {
		if !s.Valid() {
			errs = append(errs, apperror.FieldError{Field: "status", Issue: fmt.Sprintf("unknown status %q", s)})
		}
	}
	if f.Currency != "" {
		f.Currency = strings.ToUpper(f.Currency)
		if _, ok := Currencies[f.Currency]; !ok {
			errs = append(errs, apperror.FieldError{Field: "currency", Issue: "unsupported currency"})
		}
	}
	if f.MinAmount < 0 || f.MaxAmount < 0 {
		errs = append(errs, apperror.FieldError{Field: "amount", Issue: "amount bounds must not be negative"})
	}
	if f.MaxAmount > 0 && f.MinAmount > f.MaxAmount {
		errs = append(errs, apperror.FieldError{Field: "min_amount", Issue: "must not exceed max_amount"})
	}
	if !f.CreatedFrom.IsZero() && !f.CreatedTo.IsZero() && f.CreatedFrom.After(f.CreatedTo) {
		errs = append(errs, apperror.FieldError{Field: "created_from", Issue: "must not be after created_to"})
	}
	if len(f.Query) > 100 {
		errs = append(errs, apperror.FieldError{Field: "q", Issue: "must be at most 100 characters"})
	}
	return errs
}
