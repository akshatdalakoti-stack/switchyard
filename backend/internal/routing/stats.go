package routing

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// WindowStats are a gateway's persisted statistics over a time window,
// computed from payment_attempts and payments. Unlike the router's in-memory
// EWMAs they survive restarts and cover every API instance.
type WindowStats struct {
	Attempts int64 `json:"attempts"`
	Approved int64 `json:"approved"`
	Declined int64 `json:"declined"`
	Errors   int64 `json:"errors"`
	Timeouts int64 `json:"timeouts"`
	// SuccessRate is the share of attempts the gateway answered (approved or
	// declined); declines are the issuer's decision, not a gateway failure.
	SuccessRate  float64          `json:"success_rate"`
	ApprovalRate float64          `json:"approval_rate"`
	AvgLatencyMS float64          `json:"avg_latency_ms"`
	P95LatencyMS float64          `json:"p95_latency_ms"`
	Captured     []CapturedVolume `json:"captured"`
}

// CapturedVolume is what a gateway captured in one currency.
type CapturedVolume struct {
	Currency    string `json:"currency"`
	Payments    int64  `json:"payments"`
	Amount      int64  `json:"amount"`
	GatewayFees int64  `json:"gateway_fees"`
}

// StatsStore computes gateway statistics in PostgreSQL.
type StatsStore struct{ db *pgxpool.Pool }

// NewStatsStore returns a StatsStore.
func NewStatsStore(pool *pgxpool.Pool) *StatsStore { return &StatsStore{db: pool} }

// Window returns per-gateway statistics for the last `window`.
func (s *StatsStore) Window(ctx context.Context, window time.Duration) (map[string]*WindowStats, error) {
	out := map[string]*WindowStats{}
	get := func(g string) *WindowStats {
		if out[g] == nil {
			out[g] = &WindowStats{Captured: []CapturedVolume{}}
		}
		return out[g]
	}
	ms := window.Milliseconds()

	rows, err := s.db.Query(ctx, `
		SELECT gateway, count(*),
		       count(*) FILTER (WHERE outcome = 'approved'),
		       count(*) FILTER (WHERE outcome = 'declined'),
		       count(*) FILTER (WHERE outcome = 'error'),
		       count(*) FILTER (WHERE outcome = 'timeout'),
		       COALESCE(avg(latency_ms), 0)::float8,
		       COALESCE(percentile_cont(0.95) WITHIN GROUP (ORDER BY latency_ms), 0)::float8
		FROM payment_attempts
		WHERE created_at > now() - $1::bigint * interval '1 millisecond'
		GROUP BY gateway`, ms)
	if err != nil {
		return nil, fmt.Errorf("routing: attempt stats: %w", err)
	}
	for rows.Next() {
		var (
			g  string
			st WindowStats
		)
		if err := rows.Scan(&g, &st.Attempts, &st.Approved, &st.Declined, &st.Errors, &st.Timeouts, &st.AvgLatencyMS, &st.P95LatencyMS); err != nil {
			rows.Close()
			return nil, err
		}
		if st.Attempts > 0 {
			st.SuccessRate = float64(st.Approved+st.Declined) / float64(st.Attempts)
			st.ApprovalRate = float64(st.Approved) / float64(st.Attempts)
		}
		w := get(g)
		captured := w.Captured
		*w = st
		w.Captured = captured
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = s.db.Query(ctx, `
		SELECT gateway, currency, count(*), COALESCE(sum(amount), 0), COALESCE(sum(gateway_fee), 0)
		FROM payments
		WHERE status IN ('SUCCESS', 'PARTIALLY_REFUNDED', 'REFUNDED')
		  AND processed_at > now() - $1::bigint * interval '1 millisecond'
		GROUP BY gateway, currency
		ORDER BY gateway, currency`, ms)
	if err != nil {
		return nil, fmt.Errorf("routing: captured volume: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			g string
			v CapturedVolume
		)
		if err := rows.Scan(&g, &v.Currency, &v.Payments, &v.Amount, &v.GatewayFees); err != nil {
			return nil, err
		}
		w := get(g)
		w.Captured = append(w.Captured, v)
	}
	return out, rows.Err()
}
