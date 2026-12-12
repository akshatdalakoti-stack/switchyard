// Package health aggregates dependency health checks.
//
// Components register a named Check (Postgres ping, Redis ping, Kafka
// metadata fetch, ...). Run executes all checks concurrently, each bounded by
// its own timeout, so one hung dependency cannot stall the health endpoint or
// hide the state of the others.
//
// The registry also has a "draining" flag. During graceful shutdown the
// server marks itself draining before it stops accepting connections, which
// makes the readiness report fail immediately; a load balancer polling it stops
// routing new payments here while in-flight ones finish.
package health

import (
	"context"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Status is the state of the service or a single component.
type Status string

const (
	StatusUp       Status = "up"
	StatusDown     Status = "down"
	StatusDraining Status = "draining"
)

// Check reports whether a dependency is usable. It must respect ctx
// cancellation.
type Check func(ctx context.Context) error

// ComponentResult is the outcome of one check.
type ComponentResult struct {
	Status    Status  `json:"status"`
	LatencyMS float64 `json:"latency_ms"`
	Error     string  `json:"error,omitempty"`
}

// Report is the aggregate health of the service.
type Report struct {
	Status     Status                     `json:"status"`
	Components map[string]ComponentResult `json:"components"`
}

// Healthy reports whether the service should receive traffic.
func (r Report) Healthy() bool { return r.Status == StatusUp }

type namedCheck struct {
	name  string
	check Check
}

// Registry holds the registered checks. It is safe for concurrent use.
type Registry struct {
	timeout  time.Duration
	draining atomic.Bool

	mu     sync.RWMutex
	checks []namedCheck
}

// NewRegistry returns a registry that gives each check at most timeout to
// complete.
func NewRegistry(timeout time.Duration) *Registry {
	return &Registry{timeout: timeout}
}

// Register adds a named check. Registering the same name twice replaces the
// earlier check.
func (r *Registry) Register(name string, c Check) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.checks {
		if r.checks[i].name == name {
			r.checks[i].check = c
			return
		}
	}
	r.checks = append(r.checks, namedCheck{name: name, check: c})
	sort.Slice(r.checks, func(i, j int) bool { return r.checks[i].name < r.checks[j].name })
}

// SetDraining marks the service as shutting down. It is irreversible for the
// life of the process.
func (r *Registry) SetDraining() { r.draining.Store(true) }

// Draining reports whether SetDraining has been called.
func (r *Registry) Draining() bool { return r.draining.Load() }

// Run executes every check concurrently and returns the aggregate report.
func (r *Registry) Run(ctx context.Context) Report {
	r.mu.RLock()
	checks := make([]namedCheck, len(r.checks))
	copy(checks, r.checks)
	r.mu.RUnlock()

	results := make([]ComponentResult, len(checks))
	var wg sync.WaitGroup
	for i, nc := range checks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = r.runOne(ctx, nc.check)
		}()
	}
	wg.Wait()

	report := Report{Status: StatusUp, Components: make(map[string]ComponentResult, len(checks))}
	for i, nc := range checks {
		report.Components[nc.name] = results[i]
		if results[i].Status != StatusUp {
			report.Status = StatusDown
		}
	}
	if r.Draining() {
		report.Status = StatusDraining
	}
	return report
}

// runOne executes a single check with a timeout. The check runs in its own
// goroutine so that a check which ignores ctx still cannot block the report
// beyond the timeout (the goroutine is abandoned and exits when the check
// eventually returns; the buffered channel guarantees it never blocks).
func (r *Registry) runOne(parent context.Context, check Check) ComponentResult {
	ctx, cancel := context.WithTimeout(parent, r.timeout)
	defer cancel()

	start := time.Now()
	done := make(chan error, 1)
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				done <- errors.New("health check panicked")
			}
		}()
		done <- check(ctx)
	}()

	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		err = ctx.Err()
	}

	res := ComponentResult{
		Status:    StatusUp,
		LatencyMS: float64(time.Since(start).Microseconds()) / 1000,
	}
	if err != nil {
		res.Status = StatusDown
		if errors.Is(err, context.DeadlineExceeded) {
			res.Error = "check timed out"
		} else {
			res.Error = err.Error()
		}
	}
	return res
}
