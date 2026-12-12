package server

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akshatdalakoti-stack/switchyard/internal/logger"
)

// startServer runs Serve in the background on a random local port and
// returns the base URL and a channel that receives Serve's result.
func startServer(t *testing.T, ctx context.Context, h http.Handler, opts Options) (string, <-chan error) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if opts.Logger == nil {
		opts.Logger = logger.Discard()
	}

	done := make(chan error, 1)
	go func() { done <- Serve(ctx, ln, &http.Server{Handler: h, ReadHeaderTimeout: time.Second}, opts) }()
	return "http://" + ln.Addr().String(), done
}

// An in-flight request must complete successfully even though shutdown was
// requested while it was running.
func TestGracefulShutdownDrainsInFlightRequests(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		time.Sleep(200 * time.Millisecond) // simulate a slow gateway call
		_, _ = io.WriteString(w, "charged")
	})

	var drained, closed atomic.Bool
	ctx, cancel := context.WithCancel(context.Background())
	url, done := startServer(t, ctx, h, Options{
		ShutdownTimeout: 2 * time.Second,
		BeforeShutdown:  []func(){func() { drained.Store(true) }},
		AfterShutdown: []func(context.Context) error{func(context.Context) error {
			closed.Store(true)
			return nil
		}},
	})

	type result struct {
		body string
		err  error
	}
	resCh := make(chan result, 1)
	go func() {
		resp, err := http.Get(url)
		if err != nil {
			resCh <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		resCh <- result{body: string(b), err: err}
	}()

	<-started
	cancel() // shutdown while the request is in flight

	res := <-resCh
	if res.err != nil || res.body != "charged" {
		t.Fatalf("in-flight request did not complete: body=%q err=%v", res.body, res.err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned %v after a clean shutdown", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after shutdown")
	}

	if !drained.Load() || !closed.Load() {
		t.Errorf("hooks not run: before=%v after=%v", drained.Load(), closed.Load())
	}
}

// A request that outlives the shutdown timeout is cut off, and Serve reports
// the unclean shutdown instead of pretending it was graceful.
func TestShutdownTimeoutForcesClose(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(started)
		<-release
	})

	ctx, cancel := context.WithCancel(context.Background())
	url, done := startServer(t, ctx, h, Options{ShutdownTimeout: 100 * time.Millisecond})

	go func() {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
		}
	}()
	<-started
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected an error when the shutdown deadline is exceeded")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve hung past the shutdown timeout")
	}
}
