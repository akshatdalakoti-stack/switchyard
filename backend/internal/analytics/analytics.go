// Package analytics computes the dashboard's overview figures directly from
// the payments, fraud and attempts tables. Every figure is a query over the
// source of truth, so the dashboard can never disagree with the ledger or
// the payment records.
package analytics

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Overview summarises payment activity over a time window.
type Overview struct {
	WindowHours int       `json:"window_hours"`
	GeneratedAt time.Time `json:"generated_at"`

	Totals Totals `json:"totals"`
	// SuccessRate is captured / (captured + failed); in-flight payments are
	// excluded because their outcome is not known yet.
	SuccessRate float64 `json:"success_rate"`
	// Processing time from creation to final status, in milliseconds.
	AvgProcessingMS float64 `json:"avg_processing_ms"`
	P95ProcessingMS float64 `json:"p95_processing_ms"`

	Fraud        FraudSummary     `json:"fraud"`
	Volume       []CurrencyVolume `json:"volume"`
	Hourly       []HourBucket     `json:"hourly"`
	Gateways     []GatewayShare   `json:"gateways"`
	FailureCodes []CodeCount      `json:"failure_codes"`
}

// Totals counts payments by outcome.
type Totals struct {
	Payments int64 `json:"payments"`
	Captured int64 `json:"captured"`
	Failed   int64 `json:"failed"`
	InFlight int64 `json:"in_flight"`
	Refunded int64 `json:"refunded"` // partially or fully
}

// FraudSummary counts flagged payments.
type FraudSummary struct {
	Alerts  int64 `json:"alerts"`  // MEDIUM + HIGH
	Blocked int64 `json:"blocked"` // HIGH
}

// CurrencyVolume is money moved in one currency (minor units).
type CurrencyVolume struct {
	Currency     string `json:"currency"`
	Captured     int64  `json:"captured"`
	Count        int64  `json:"count"`
	Refunded     int64  `json:"refunded"`
	PlatformFees int64  `json:"platform_fees"`
	GatewayFees  int64  `json:"gateway_fees"`
}

// HourBucket is one hour of outcomes. Every hour of the window is present,
// including empty ones, so charts never silently skip time.
type HourBucket struct {
	Hour     time.Time `json:"hour"`
	Captured int64     `json:"captured"`
	Failed   int64     `json:"failed"`
}

// GatewayShare is a gateway's share of captured payments.
type GatewayShare struct {
	Gateway  string  `json:"gateway"`
	Captured int64   `json:"captured"`
	Share    float64 `json:"share"`
}

// CodeCount is how often a failure code occurred.
type CodeCount struct {
	Code  string `json:"code"`
	Count int64  `json:"count"`
}

// Store runs the analytics queries.
type Store struct{ db *pgxpool.Pool }

// NewStore returns a Store.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{db: pool} }

const captured = `('SUCCESS', 'PARTIALLY_REFUNDED', 'REFUNDED')`

// Overview computes the overview for the last `hours` hours (1-168).
func (s *Store) Overview(ctx context.Context, hours int) (Overview, error) {
	if hours < 1 || hours > 168 {
		return Overview{}, fmt.Errorf("analytics: window must be 1-168 hours, got %d", hours)
	}
	o := Overview{WindowHours: hours, GeneratedAt: time.Now().UTC()}
	since := time.Duration(hours) * time.Hour

	if err := s.db.QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE status IN `+captured+`),
		       count(*) FILTER (WHERE status = 'FAILED'),
		       count(*) FILTER (WHERE status IN ('PENDING', 'PROCESSING')),
		       count(*) FILTER (WHERE status IN ('PARTIALLY_REFUNDED', 'REFUNDED')),
		       COALESCE(avg(EXTRACT(EPOCH FROM processed_at - created_at) * 1000), 0)::float8,
		       COALESCE(percentile_cont(0.95) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM processed_at - created_at) * 1000), 0)::float8
		FROM payments
		WHERE created_at > now() - $1::bigint * interval '1 millisecond'`, since.Milliseconds()).
		Scan(&o.Totals.Payments, &o.Totals.Captured, &o.Totals.Failed, &o.Totals.InFlight, &o.Totals.Refunded,
			&o.AvgProcessingMS, &o.P95ProcessingMS); err != nil {
		return Overview{}, fmt.Errorf("analytics: totals: %w", err)
	}
	if done := o.Totals.Captured + o.Totals.Failed; done > 0 {
		o.SuccessRate = float64(o.Totals.Captured) / float64(done)
	}

	if err := s.db.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE level IN ('MEDIUM', 'HIGH')), count(*) FILTER (WHERE level = 'HIGH')
		FROM fraud_assessments WHERE created_at > now() - $1::bigint * interval '1 millisecond'`, since.Milliseconds()).
		Scan(&o.Fraud.Alerts, &o.Fraud.Blocked); err != nil {
		return Overview{}, fmt.Errorf("analytics: fraud: %w", err)
	}

	var err error
	if o.Volume, err = collect(ctx, s.db, func(scan func(...any) error) (CurrencyVolume, error) {
		var v CurrencyVolume
		return v, scan(&v.Currency, &v.Captured, &v.Count, &v.Refunded, &v.PlatformFees, &v.GatewayFees)
	}, `
		SELECT currency, COALESCE(sum(amount), 0), count(*), COALESCE(sum(refunded_amount), 0),
		       COALESCE(sum(platform_fee), 0), COALESCE(sum(gateway_fee), 0)
		FROM payments
		WHERE status IN `+captured+` AND created_at > now() - $1::bigint * interval '1 millisecond'
		GROUP BY currency ORDER BY count(*) DESC`, since.Milliseconds()); err != nil {
		return Overview{}, fmt.Errorf("analytics: volume: %w", err)
	}

	if o.Hourly, err = collect(ctx, s.db, func(scan func(...any) error) (HourBucket, error) {
		var h HourBucket
		err := scan(&h.Hour, &h.Captured, &h.Failed)
		h.Hour = h.Hour.UTC()
		return h, err
	}, `
		SELECT h, count(p.id) FILTER (WHERE p.status IN `+captured+`), count(p.id) FILTER (WHERE p.status = 'FAILED')
		FROM generate_series(date_trunc('hour', now()) - ($1::int - 1) * interval '1 hour',
		                     date_trunc('hour', now()), interval '1 hour') AS h
		LEFT JOIN payments p ON p.created_at >= h AND p.created_at < h + interval '1 hour'
		GROUP BY h ORDER BY h`, hours); err != nil {
		return Overview{}, fmt.Errorf("analytics: hourly: %w", err)
	}

	if o.Gateways, err = collect(ctx, s.db, func(scan func(...any) error) (GatewayShare, error) {
		var g GatewayShare
		return g, scan(&g.Gateway, &g.Captured)
	}, `
		SELECT gateway, count(*) FROM payments
		WHERE status IN `+captured+` AND created_at > now() - $1::bigint * interval '1 millisecond'
		GROUP BY gateway ORDER BY count(*) DESC, gateway`, since.Milliseconds()); err != nil {
		return Overview{}, fmt.Errorf("analytics: gateways: %w", err)
	}
	for i := range o.Gateways {
		if o.Totals.Captured > 0 {
			o.Gateways[i].Share = float64(o.Gateways[i].Captured) / float64(o.Totals.Captured)
		}
	}

	if o.FailureCodes, err = collect(ctx, s.db, func(scan func(...any) error) (CodeCount, error) {
		var c CodeCount
		return c, scan(&c.Code, &c.Count)
	}, `
		SELECT failure_code, count(*) FROM payments
		WHERE status = 'FAILED' AND created_at > now() - $1::bigint * interval '1 millisecond'
		GROUP BY failure_code ORDER BY count(*) DESC, failure_code LIMIT 8`, since.Milliseconds()); err != nil {
		return Overview{}, fmt.Errorf("analytics: failure codes: %w", err)
	}
	return o, nil
}

// collect runs a query and maps every row, returning an empty (non-nil)
// slice when there are no rows so JSON shows [] rather than null.
func collect[T any](ctx context.Context, db *pgxpool.Pool, scanRow func(func(...any) error) (T, error), sql string, args ...any) ([]T, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scanRow(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
