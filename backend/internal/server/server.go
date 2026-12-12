// Package server runs an *http.Server with graceful shutdown.
//
// Shutdown sequence when ctx is cancelled (SIGINT/SIGTERM in production):
//
//  1. BeforeShutdown hooks run (the health registry is marked draining, so
//     readiness probes start failing and load balancers stop sending traffic).
//  2. http.Server.Shutdown stops accepting new connections and waits for
//     in-flight requests to finish, up to ShutdownTimeout. For a payment
//     system this matters: a request killed mid-flight leaves the client
//     unsure whether it was charged (idempotency keys make the retry safe, but
//     finishing cleanly is still better).
//  3. If the timeout expires, remaining connections are closed forcibly and
//     Serve returns an error so the exit code reflects the unclean stop.
//  4. AfterShutdown hooks run (close DB pools, flush Kafka producers) only once
//     no handler can still be using them.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// Options configures Serve.
type Options struct {
	ShutdownTimeout time.Duration
	Logger          *slog.Logger
	// BeforeShutdown runs after the stop signal, before connections drain.
	BeforeShutdown []func()
	// AfterShutdown runs after all in-flight requests have finished (or been
	// forcibly closed), in registration order.
	AfterShutdown []func(context.Context) error
}

// Serve serves srv on ln until ctx is cancelled or the server fails, then
// shuts down gracefully. It returns nil after a clean shutdown.
func Serve(ctx context.Context, ln net.Listener, srv *http.Server, opts Options) error {
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}

	serveErr := make(chan error, 1)
	go func() {
		log.Info("http server listening", slog.String("addr", ln.Addr().String()))
		// Serve always returns a non-nil error; ErrServerClosed means
		// Shutdown was called, which is the normal path.
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
			return
		}
		serveErr <- nil
	}()

	select {
	case err := <-serveErr:
		// The server died on its own (not via Shutdown).
		if err != nil {
			return fmt.Errorf("http server: %w", err)
		}
		return nil
	case <-ctx.Done():
	}

	log.Info("shutdown signal received, draining connections",
		slog.Duration("timeout", opts.ShutdownTimeout))
	for _, hook := range opts.BeforeShutdown {
		hook()
	}

	// The parent ctx is already cancelled, so derive the deadline from a
	// fresh context.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), opts.ShutdownTimeout)
	defer cancel()

	var errs []error
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("graceful shutdown timed out, forcing close", slog.Any("error", err))
		_ = srv.Close()
		errs = append(errs, fmt.Errorf("graceful shutdown: %w", err))
	}
	// Wait for the Serve goroutine so it never outlives this function.
	if err := <-serveErr; err != nil {
		errs = append(errs, fmt.Errorf("http server: %w", err))
	}

	for _, hook := range opts.AfterShutdown {
		if err := hook(shutdownCtx); err != nil {
			errs = append(errs, err)
		}
	}

	if err := errors.Join(errs...); err != nil {
		return err
	}
	log.Info("shutdown complete")
	return nil
}
