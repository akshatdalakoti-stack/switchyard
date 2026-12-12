package fraud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/akshatdalakoti-stack/switchyard/internal/database"
	"github.com/akshatdalakoti-stack/switchyard/internal/events"
)

// ErrNotFound is returned when a payment has no assessment.
var ErrNotFound = errors.New("fraud: assessment not found")

// Store persists assessments and computes features in PostgreSQL.
type Store struct{ db *pgxpool.Pool }

// NewStore returns a Store.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{db: pool} }

// Features computes the customer's history snapshot in a single query.
//
// It runs against the payments table (served by the customer/created_at
// index) rather than a separate counter store, so it is always consistent
// with what was actually charged. Phase 7 adds Redis sliding windows as a
// faster path for the velocity counts.
func (s *Store) Features(ctx context.Context, in Input) (Features, error) {
	var (
		f         Features
		tokens    int
		tokenSeen bool
	)
	err := s.db.QueryRow(ctx, `
		SELECT
		  count(*) FILTER (WHERE created_at > now() - interval '1 minute'),
		  count(*) FILTER (WHERE created_at > now() - interval '1 hour'),
		  count(*) FILTER (WHERE created_at > now() - interval '1 hour' AND status = 'FAILED'
		                   AND failure_code NOT IN ('gateway_error', 'gateway_timeout', 'fraud_blocked', 'issuer_unavailable')),
		  count(DISTINCT payment_token) FILTER (WHERE created_at > now() - interval '24 hours'),
		  COALESCE(bool_or(payment_token = $4) FILTER (WHERE created_at > now() - interval '24 hours'), false),
		  COALESCE(SUM(amount) FILTER (WHERE created_at > now() - interval '24 hours'
		                                AND currency = $2 AND status <> 'FAILED'), 0),
		  count(*) FILTER (WHERE currency = $2 AND status IN ('SUCCESS', 'PARTIALLY_REFUNDED', 'REFUNDED')),
		  COALESCE(AVG(amount) FILTER (WHERE currency = $2 AND status IN ('SUCCESS', 'PARTIALLY_REFUNDED', 'REFUNDED')), 0)::bigint
		FROM payments
		WHERE customer_id = $1 AND id <> $3`,
		in.CustomerID, in.Currency, in.PaymentID, in.Token,
	).Scan(&f.OtherLastMinute, &f.OtherLastHour, &f.DeclinesLastHour, &tokens, &tokenSeen,
		&f.Volume24h, &f.PriorSuccessful, &f.AvgSuccessfulAmount)
	if err != nil {
		return Features{}, fmt.Errorf("fraud: features: %w", err)
	}
	f.DistinctTokens24h = tokens
	if !tokenSeen {
		f.DistinctTokens24h++ // the payment being scored uses a new instrument
	}
	return f, nil
}

// Save stores a, unless the payment already has an assessment, in which case
// the stored one is returned. An assessment is decided once and never
// changes, so a retried or resumed payment gets the same decision.
//
// A MEDIUM or HIGH assessment also emits FraudDetected through the outbox,
// in the same transaction, so the event exists exactly when the assessment
// does.
func (s *Store) Save(ctx context.Context, a Assessment) (Assessment, error) {
	signals, err := json.Marshal(a.Signals)
	if err != nil {
		return Assessment{}, err
	}
	err = database.WithTx(ctx, s.db, func(tx pgx.Tx) error {
		var merchant, customer string
		err := tx.QueryRow(ctx, `
			WITH ins AS (
				INSERT INTO fraud_assessments (payment_id, score, level, decision, signals, rules_version, created_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
				ON CONFLICT (payment_id) DO NOTHING
				RETURNING payment_id
			)
			SELECT p.merchant_id, p.customer_id FROM ins JOIN payments p ON p.id = ins.payment_id`,
			a.PaymentID, a.Score, string(a.Level), string(a.Decision), signals, a.RulesVersion, a.CreatedAt).
			Scan(&merchant, &customer)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // already assessed; the stored decision wins
		}
		if err != nil {
			return fmt.Errorf("fraud: save assessment: %w", err)
		}
		if a.Level == LevelLow {
			return nil
		}
		rules := make([]string, len(a.Signals))
		for i, sig := range a.Signals {
			rules[i] = sig.Rule
		}
		return events.Enqueue(ctx, tx, events.FraudDetected, a.PaymentID, events.FraudData{
			PaymentID: a.PaymentID, MerchantID: merchant, CustomerID: customer,
			Score: a.Score, Level: string(a.Level), Decision: string(a.Decision), Rules: rules,
		})
	})
	if err != nil {
		return Assessment{}, err
	}
	return s.Get(ctx, a.PaymentID)
}

const assessmentColumns = `payment_id, score, level, decision, signals, rules_version, created_at`

func scanAssessment(row pgx.Row, extra ...any) (Assessment, error) {
	var (
		a               Assessment
		level, decision string
	)
	dest := append([]any{&a.PaymentID, &a.Score, &level, &decision, &a.Signals, &a.RulesVersion, &a.CreatedAt}, extra...)
	if err := row.Scan(dest...); err != nil {
		return Assessment{}, err
	}
	a.Level, a.Decision = Level(level), Decision(decision)
	a.CreatedAt = a.CreatedAt.UTC()
	if a.Signals == nil {
		a.Signals = []Signal{}
	}
	return a, nil
}

// Get returns the assessment for a payment, or ErrNotFound.
func (s *Store) Get(ctx context.Context, paymentID uuid.UUID) (Assessment, error) {
	a, err := scanAssessment(s.db.QueryRow(ctx, `SELECT `+assessmentColumns+` FROM fraud_assessments WHERE payment_id = $1`, paymentID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Assessment{}, ErrNotFound
	}
	return a, err
}

// Alert is a flagged (MEDIUM or HIGH) assessment with payment context.
type Alert struct {
	Assessment
	MerchantID    string `json:"merchant_id"`
	CustomerID    string `json:"customer_id"`
	Amount        int64  `json:"amount"`
	Currency      string `json:"currency"`
	PaymentStatus string `json:"payment_status"`
}

// AlertFilter narrows the alert feed. Zero values mean no filter.
type AlertFilter struct {
	Levels     []Level // default MEDIUM and HIGH
	MerchantID string
	CustomerID string
	Since      time.Time
	Limit      int
	// After is the keyset cursor (created_at, payment_id) of the last alert
	// on the previous page.
	AfterTime time.Time
	AfterID   uuid.UUID
}

// AlertPage is one page of alerts, newest first.
type AlertPage struct {
	Alerts  []Alert
	HasMore bool
}

// Alerts lists flagged assessments, newest first, using the partial index
// fraud_alerts_idx.
func (s *Store) Alerts(ctx context.Context, f AlertFilter) (AlertPage, error) {
	var (
		where = []string{"a.level IN ('MEDIUM', 'HIGH')"}
		args  []any
	)
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	if len(f.Levels) > 0 {
		ls := make([]string, len(f.Levels))
		for i, l := range f.Levels {
			ls[i] = string(l)
		}
		where = append(where, "a.level = ANY("+arg(ls)+")")
	}
	if f.MerchantID != "" {
		where = append(where, "p.merchant_id = "+arg(f.MerchantID))
	}
	if f.CustomerID != "" {
		where = append(where, "p.customer_id = "+arg(f.CustomerID))
	}
	if !f.Since.IsZero() {
		where = append(where, "a.created_at >= "+arg(f.Since))
	}
	if f.AfterID != uuid.Nil {
		where = append(where, fmt.Sprintf("(a.created_at, a.payment_id) < (%s, %s)", arg(f.AfterTime), arg(f.AfterID)))
	}

	rows, err := s.db.Query(ctx, `
		SELECT a.payment_id, a.score, a.level, a.decision, a.signals, a.rules_version, a.created_at,
		       p.merchant_id, p.customer_id, p.amount, p.currency, p.status
		FROM fraud_assessments a JOIN payments p ON p.id = a.payment_id
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY a.created_at DESC, a.payment_id DESC
		LIMIT `+arg(f.Limit+1), args...)
	if err != nil {
		return AlertPage{}, fmt.Errorf("fraud: alerts: %w", err)
	}
	defer rows.Close()

	var out []Alert
	for rows.Next() {
		var al Alert
		a, err := scanAssessment(rows, &al.MerchantID, &al.CustomerID, &al.Amount, &al.Currency, &al.PaymentStatus)
		if err != nil {
			return AlertPage{}, err
		}
		al.Assessment = a
		out = append(out, al)
	}
	if err := rows.Err(); err != nil {
		return AlertPage{}, err
	}
	page := AlertPage{Alerts: out}
	if len(out) > f.Limit {
		page.Alerts, page.HasMore = out[:f.Limit], true
	}
	if page.Alerts == nil {
		page.Alerts = []Alert{}
	}
	return page, nil
}
