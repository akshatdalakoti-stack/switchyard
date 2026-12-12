// Package logger builds the service's structured (log/slog) logger and
// carries request-scoped loggers through context.Context.
//
// Business code never imports a global logger. Handlers receive a logger that
// already has request_id attached (see middleware.RequestID) and pass the
// context down, so a log line written deep inside the payment engine can still
// be correlated with the HTTP request that caused it.
package logger

import (
	"context"
	"io"
	"log/slog"

	"github.com/akshatdalakoti-stack/switchyard/internal/config"
)

// New returns a logger writing to w in the configured format, with service
// and environment attached to every record.
func New(w io.Writer, cfg config.Config) *slog.Logger {
	opts := &slog.HandlerOptions{Level: cfg.Log.Level}

	var h slog.Handler
	if cfg.Log.Format == "text" {
		h = slog.NewTextHandler(w, opts)
	} else {
		h = slog.NewJSONHandler(w, opts)
	}

	return slog.New(h).With(
		slog.String("service", cfg.Service),
		slog.String("env", string(cfg.Env)),
	)
}

// Discard returns a logger that drops everything. Useful in tests.
func Discard() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

type ctxKey struct{}

// WithContext returns a copy of ctx carrying l.
func WithContext(ctx context.Context, l *slog.Logger) context.Context {
	return context.WithValue(ctx, ctxKey{}, l)
}

// FromContext returns the logger stored in ctx. If none is stored it returns
// slog.Default(), so callers never need a nil check.
func FromContext(ctx context.Context) *slog.Logger {
	if l, ok := ctx.Value(ctxKey{}).(*slog.Logger); ok && l != nil {
		return l
	}
	return slog.Default()
}
