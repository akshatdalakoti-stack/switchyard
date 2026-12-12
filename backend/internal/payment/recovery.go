package payment

import (
	"context"
	"log/slog"
	"time"
)

// Recoverer finishes payments that were left in PENDING or PROCESSING, for
// example because the process crashed between the gateway call and recording
// its outcome, or the database was briefly unavailable.
//
// It only touches payments untouched for longer than StuckAfter, which is
// configured to exceed the gateway timeout plus the finalisation deadline, so
// it never races a request that is still legitimately in flight. Even if it
// did, Resume is safe under concurrency (CAS transitions plus gateway-side
// idempotency on the payment ID), so running it on several instances at once
// is correct, merely redundant.
type Recoverer struct {
	Service *Service
	Store   Store
	// Refunds, if set, also resumes refunds stuck in PENDING.
	Refunds    RefundStore
	StuckAfter time.Duration
	Interval   time.Duration
	BatchSize  int
	Logger     *slog.Logger
}

// Run sweeps every Interval until ctx is cancelled.
func (r *Recoverer) Run(ctx context.Context) {
	t := time.NewTicker(r.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.RecoverOnce(ctx)
		}
	}
}

// RecoverOnce resumes one batch of stuck payments and refunds and returns
// how many reached a final state.
func (r *Recoverer) RecoverOnce(ctx context.Context) int {
	return r.recoverPayments(ctx) + r.recoverRefunds(ctx)
}

func (r *Recoverer) recoverRefunds(ctx context.Context) int {
	if r.Refunds == nil {
		return 0
	}
	stuck, err := r.Refunds.ListStuckRefunds(ctx, r.StuckAfter, r.BatchSize)
	if err != nil {
		if ctx.Err() == nil {
			r.Logger.Warn("refund recovery: list stuck refunds failed", slog.Any("error", err))
		}
		return 0
	}
	recovered := 0
	for _, rf := range stuck {
		if ctx.Err() != nil {
			break
		}
		final, err := r.Service.ResumeRefund(ctx, rf)
		if err != nil {
			r.Logger.Warn("refund recovery: resume failed", slog.String("refund_id", rf.ID.String()), slog.Any("error", err))
			continue
		}
		if final.Status != RefundPending {
			recovered++
			r.Logger.Info("refund recovered", slog.String("refund_id", rf.ID.String()), slog.String("to", string(final.Status)))
		}
	}
	return recovered
}

func (r *Recoverer) recoverPayments(ctx context.Context) int {
	stuck, err := r.Store.ListStuck(ctx, r.StuckAfter, r.BatchSize)
	if err != nil {
		if ctx.Err() == nil {
			r.Logger.Warn("payment recovery: list stuck payments failed", slog.Any("error", err))
		}
		return 0
	}

	recovered := 0
	for _, p := range stuck {
		if ctx.Err() != nil {
			break
		}
		final, err := r.Service.Resume(ctx, p)
		if err != nil {
			r.Logger.Warn("payment recovery: resume failed",
				slog.String("payment_id", p.ID.String()), slog.Any("error", err))
			continue
		}
		if !final.Status.InFlight() {
			recovered++
			r.Logger.Info("payment recovered",
				slog.String("payment_id", p.ID.String()),
				slog.String("from", string(p.Status)),
				slog.String("to", string(final.Status)))
		}
	}
	return recovered
}
