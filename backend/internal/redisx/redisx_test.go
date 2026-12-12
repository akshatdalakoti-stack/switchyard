package redisx_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akshatdalakoti-stack/switchyard/internal/redisx"
	"github.com/akshatdalakoti-stack/switchyard/internal/testutil/testinfra"
)

func TestLimiterAllowsUpToLimit(t *testing.T) {
	t.Parallel()
	rdb, prefix := testinfra.Redis(t)
	l := redisx.NewLimiter(rdb, prefix)
	ctx := context.Background()

	for i := range 3 {
		r, err := l.Allow(ctx, "k", 3, time.Minute)
		if err != nil || !r.Allowed || r.Remaining() != 2-i {
			t.Fatalf("call %d: %+v %v", i, r, err)
		}
	}
	r, err := l.Allow(ctx, "k", 3, time.Minute)
	if err != nil || r.Allowed || r.RetryAfter <= 0 || r.RetryAfter > time.Minute {
		t.Fatalf("4th call should be refused with a retry-after, got %+v %v", r, err)
	}
	// Refused calls are not recorded: the count stays at the limit.
	if r, _ := l.Peek(ctx, "k", 3, time.Minute); r.Count != 3 {
		t.Fatalf("count after a refused call = %d, want 3", r.Count)
	}
}

func TestLimiterWindowSlides(t *testing.T) {
	t.Parallel()
	rdb, prefix := testinfra.Redis(t)
	l := redisx.NewLimiter(rdb, prefix)
	ctx := context.Background()

	for range 2 {
		l.Allow(ctx, "w", 2, 200*time.Millisecond)
	}
	if r, _ := l.Allow(ctx, "w", 2, 200*time.Millisecond); r.Allowed {
		t.Fatal("over the limit inside the window")
	}
	time.Sleep(250 * time.Millisecond)
	if r, _ := l.Allow(ctx, "w", 2, 200*time.Millisecond); !r.Allowed {
		t.Fatal("old events should have slid out of the window")
	}
}

// 50 concurrent requests against a limit of 10: exactly 10 get through (the
// Lua script makes check-and-increment atomic).
func TestLimiterIsAtomicUnderConcurrency(t *testing.T) {
	t.Parallel()
	rdb, prefix := testinfra.Redis(t)
	l := redisx.NewLimiter(rdb, prefix)

	var allowed atomic.Int32
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r, err := l.Allow(context.Background(), "c", 10, time.Minute); err == nil && r.Allowed {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if allowed.Load() != 10 {
		t.Fatalf("%d allowed, want exactly 10", allowed.Load())
	}
}

func TestLoginGuard(t *testing.T) {
	t.Parallel()
	rdb, prefix := testinfra.Redis(t)
	g := &redisx.LoginGuard{L: redisx.NewLimiter(rdb, prefix), MaxFailures: 3, Window: time.Minute}
	ctx := context.Background()

	for range 3 {
		if ok, _, _ := g.Check(ctx, "a@x.io", "1.2.3.4"); !ok {
			t.Fatal("blocked before reaching the limit")
		}
		_ = g.Failed(ctx, "a@x.io", "1.2.3.4")
	}
	ok, retry, err := g.Check(ctx, "a@x.io", "1.2.3.4")
	if err != nil || ok || retry <= 0 {
		t.Fatalf("after 3 failures: ok=%v retry=%s err=%v", ok, retry, err)
	}
	// The same account from another IP, and another account from this IP,
	// are unaffected (no victim lockout, no collateral damage).
	if ok, _, _ := g.Check(ctx, "a@x.io", "5.6.7.8"); !ok {
		t.Error("the account was locked out from every IP")
	}
	if ok, _, _ := g.Check(ctx, "b@x.io", "1.2.3.4"); !ok {
		t.Error("another account on the same IP was blocked by the per-account limit")
	}
	// A success clears the account+IP window.
	_ = g.Succeeded(ctx, "a@x.io", "1.2.3.4")
	if ok, _, _ := g.Check(ctx, "a@x.io", "1.2.3.4"); !ok {
		t.Error("successful login did not reset the window")
	}
}

func TestLockerIsTokenChecked(t *testing.T) {
	t.Parallel()
	rdb, prefix := testinfra.Redis(t)
	l := redisx.NewLocker(rdb, prefix)
	ctx := context.Background()

	tok, ok, err := l.TryLock(ctx, "idem:k", time.Minute)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, ok, _ := l.TryLock(ctx, "idem:k", time.Minute); ok {
		t.Fatal("lock taken twice")
	}
	_ = l.Unlock(ctx, "idem:k", "someone-elses-token")
	if _, ok, _ := l.TryLock(ctx, "idem:k", time.Minute); ok {
		t.Fatal("a wrong token released the lock")
	}
	_ = l.Unlock(ctx, "idem:k", tok)
	if _, ok, _ := l.TryLock(ctx, "idem:k", time.Minute); !ok {
		t.Fatal("the owner's unlock did not release the lock")
	}
}
