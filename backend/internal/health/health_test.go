package health

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRunAllUp(t *testing.T) {
	t.Parallel()

	r := NewRegistry(time.Second)
	r.Register("postgres", func(context.Context) error { return nil })
	r.Register("redis", func(context.Context) error { return nil })

	rep := r.Run(context.Background())
	if !rep.Healthy() {
		t.Fatalf("expected healthy report, got %+v", rep)
	}
	if len(rep.Components) != 2 {
		t.Fatalf("expected 2 components, got %d", len(rep.Components))
	}
}

func TestRunNoChecksIsHealthy(t *testing.T) {
	t.Parallel()

	if rep := NewRegistry(time.Second).Run(context.Background()); !rep.Healthy() {
		t.Fatalf("registry with no checks should be healthy, got %+v", rep)
	}
}

func TestRunOneFailureMarksServiceDown(t *testing.T) {
	t.Parallel()

	r := NewRegistry(time.Second)
	r.Register("postgres", func(context.Context) error { return nil })
	r.Register("kafka", func(context.Context) error { return errors.New("no brokers") })

	rep := r.Run(context.Background())
	if rep.Status != StatusDown {
		t.Fatalf("Status = %s, want down", rep.Status)
	}
	if got := rep.Components["kafka"]; got.Status != StatusDown || got.Error != "no brokers" {
		t.Errorf("kafka result = %+v", got)
	}
	if got := rep.Components["postgres"]; got.Status != StatusUp {
		t.Errorf("a failing check must not affect others; postgres = %+v", got)
	}
}

// A check that ignores its context must not be able to hang the report.
func TestRunTimesOutHungCheck(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	r := NewRegistry(50 * time.Millisecond)
	r.Register("stuck", func(context.Context) error {
		<-release // ignores ctx on purpose
		return nil
	})

	start := time.Now()
	rep := r.Run(context.Background())
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Run took %s; the timeout was not enforced", elapsed)
	}
	if got := rep.Components["stuck"]; got.Status != StatusDown || got.Error != "check timed out" {
		t.Errorf("stuck result = %+v", got)
	}
}

// Checks run concurrently: total time is roughly the slowest check, not the
// sum of all of them.
func TestRunIsConcurrent(t *testing.T) {
	t.Parallel()

	r := NewRegistry(time.Second)
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		r.Register(name, func(ctx context.Context) error {
			select {
			case <-time.After(100 * time.Millisecond):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}

	start := time.Now()
	rep := r.Run(context.Background())
	elapsed := time.Since(start)

	if !rep.Healthy() {
		t.Fatalf("expected healthy, got %+v", rep)
	}
	if elapsed > 400*time.Millisecond {
		t.Errorf("5 x 100ms checks took %s; they are not running concurrently", elapsed)
	}
}

func TestRunRecoversPanickingCheck(t *testing.T) {
	t.Parallel()

	r := NewRegistry(time.Second)
	r.Register("broken", func(context.Context) error { panic("boom") })

	rep := r.Run(context.Background())
	if got := rep.Components["broken"]; got.Status != StatusDown {
		t.Errorf("panicking check should be down, got %+v", got)
	}
}

func TestDrainingOverridesHealthyChecks(t *testing.T) {
	t.Parallel()

	r := NewRegistry(time.Second)
	r.Register("postgres", func(context.Context) error { return nil })
	r.SetDraining()

	rep := r.Run(context.Background())
	if rep.Status != StatusDraining || rep.Healthy() {
		t.Fatalf("draining service must not report healthy, got %+v", rep)
	}
}

func TestRegisterReplacesSameName(t *testing.T) {
	t.Parallel()

	r := NewRegistry(time.Second)
	r.Register("db", func(context.Context) error { return errors.New("old") })
	r.Register("db", func(context.Context) error { return nil })

	rep := r.Run(context.Background())
	if len(rep.Components) != 1 || !rep.Healthy() {
		t.Fatalf("re-registering should replace the check, got %+v", rep)
	}
}
