// Package redisx holds GoPayCore's Redis-backed helpers: a sliding-window
// rate limiter, a login brute-force guard, and a short-lived lock used as
// the idempotency fast path.
//
// Redis is an accelerator here, never a source of truth. Every guarantee
// that matters for money (no duplicate payments, balanced books) is enforced
// by PostgreSQL. If Redis is unavailable, these helpers report an error and
// their callers fall back to the PostgreSQL path or skip the limit, logging
// the outage.
package redisx

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Connect parses a redis:// URL and verifies the server answers.
func Connect(ctx context.Context, url string) (*redis.Client, error) {
	opts, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("redis: REDIS_URL could not be parsed")
	}
	opts.DialTimeout = 2 * time.Second
	opts.ReadTimeout = 500 * time.Millisecond
	opts.WriteTimeout = 500 * time.Millisecond
	c := redis.NewClient(opts)
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := c.Ping(pctx).Err(); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("redis: ping %s: %w", opts.Addr, err)
	}
	return c, nil
}

// slidingWindow is one atomic script for all three limiter operations, so
// concurrent requests can never both see "one slot left" and both take it.
//
// The key is a sorted set of event timestamps (ms). Entries older than the
// window are trimmed on every call; the set's size is the count.
//
//	ARGV: now_ms, window_ms, limit, member, mode ("allow" | "peek" | "record")
//	returns {allowed (0|1), count, retry_after_ms}
var slidingWindow = redis.NewScript(`
local key, now, window, limit, member, mode = KEYS[1], tonumber(ARGV[1]), tonumber(ARGV[2]), tonumber(ARGV[3]), ARGV[4], ARGV[5]
redis.call('ZREMRANGEBYSCORE', key, '-inf', now - window)
local count = redis.call('ZCARD', key)
local allowed = 0
if mode == 'record' then
  redis.call('ZADD', key, now, member)
  count = count + 1
  if count <= limit then allowed = 1 end
elseif count < limit then
  allowed = 1
  if mode == 'allow' then
    redis.call('ZADD', key, now, member)
    count = count + 1
  end
end
redis.call('PEXPIRE', key, window)
local retry = 0
if allowed == 0 then
  local oldest = redis.call('ZRANGE', key, 0, 0, 'WITHSCORES')
  if #oldest > 0 then retry = tonumber(oldest[2]) + window - now end
end
return {allowed, count, retry}
`)

// Limiter is a sliding-window counter per key.
type Limiter struct {
	rdb    redis.UniversalClient
	prefix string
	now    func() time.Time
}

// NewLimiter returns a limiter whose keys are namespaced by prefix.
func NewLimiter(rdb redis.UniversalClient, prefix string) *Limiter {
	return &Limiter{rdb: rdb, prefix: prefix, now: time.Now}
}

// Result is a limiter decision.
type Result struct {
	Allowed    bool
	Count      int
	Limit      int
	RetryAfter time.Duration
}

// Remaining is how many more events fit in the window.
func (r Result) Remaining() int { return max(r.Limit-r.Count, 0) }

func (l *Limiter) run(ctx context.Context, mode, key string, limit int, window time.Duration) (Result, error) {
	var b [6]byte
	_, _ = rand.Read(b[:])
	now := l.now().UnixMilli()
	res, err := slidingWindow.Run(ctx, l.rdb, []string{l.prefix + key},
		now, window.Milliseconds(), limit, fmt.Sprintf("%d-%s", now, hex.EncodeToString(b[:])), mode).Int64Slice()
	if err != nil {
		return Result{}, fmt.Errorf("redis: rate limit %s: %w", key, err)
	}
	return Result{Allowed: res[0] == 1, Count: int(res[1]), Limit: limit, RetryAfter: time.Duration(res[2]) * time.Millisecond}, nil
}

// Allow consumes one slot if one is free. Rejected calls are not recorded,
// so a client that keeps hammering does not extend its own block.
func (l *Limiter) Allow(ctx context.Context, key string, limit int, window time.Duration) (Result, error) {
	return l.run(ctx, "allow", key, limit, window)
}

// Peek reports whether a slot is free without consuming it.
func (l *Limiter) Peek(ctx context.Context, key string, limit int, window time.Duration) (Result, error) {
	return l.run(ctx, "peek", key, limit, window)
}

// Record adds an event unconditionally (e.g. a failed login).
func (l *Limiter) Record(ctx context.Context, key string, limit int, window time.Duration) (Result, error) {
	return l.run(ctx, "record", key, limit, window)
}

// Reset clears a key (e.g. after a successful login).
func (l *Limiter) Reset(ctx context.Context, key string) error {
	return l.rdb.Del(ctx, l.prefix+key).Err()
}

// LoginGuard throttles password guessing. Two windows apply:
//
//   - per email + IP (default 5 failures / 15 min): stops guessing one
//     account from one place, without letting an attacker lock the real
//     user out from their own IP;
//   - per IP (10x that): stops one source spraying many accounts.
//
// Only failures count; a successful login clears the email+IP window.
type LoginGuard struct {
	L           *Limiter
	MaxFailures int
	Window      time.Duration
}

func (g *LoginGuard) keys(email, ip string) (pair, perIP string) {
	return "login:pair:" + email + "|" + ip, "login:ip:" + ip
}

// Check reports whether a login attempt may proceed.
func (g *LoginGuard) Check(ctx context.Context, email, ip string) (allowed bool, retryAfter time.Duration, err error) {
	pair, perIP := g.keys(email, ip)
	for _, k := range []struct {
		key   string
		limit int
	}{{pair, g.MaxFailures}, {perIP, g.MaxFailures * 10}} {
		r, err := g.L.Peek(ctx, k.key, k.limit, g.Window)
		if err != nil {
			return true, 0, err
		}
		if !r.Allowed {
			return false, r.RetryAfter, nil
		}
	}
	return true, 0, nil
}

// Failed records a failed attempt.
func (g *LoginGuard) Failed(ctx context.Context, email, ip string) error {
	pair, perIP := g.keys(email, ip)
	if _, err := g.L.Record(ctx, pair, g.MaxFailures, g.Window); err != nil {
		return err
	}
	_, err := g.L.Record(ctx, perIP, g.MaxFailures*10, g.Window)
	return err
}

// Succeeded clears the account+IP failure window.
func (g *LoginGuard) Succeeded(ctx context.Context, email, ip string) error {
	pair, _ := g.keys(email, ip)
	return g.L.Reset(ctx, pair)
}

// unlockScript deletes the lock only if it still holds our token, so a slow
// holder whose lock already expired cannot release someone else's lock.
var unlockScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end
return 0`)

// Locker is a token-checked lock with expiry (SET NX PX).
type Locker struct {
	rdb    redis.UniversalClient
	prefix string
}

// NewLocker returns a locker whose keys are namespaced by prefix.
func NewLocker(rdb redis.UniversalClient, prefix string) *Locker {
	return &Locker{rdb: rdb, prefix: prefix}
}

// TryLock takes the lock for ttl if it is free. ok=false means someone else
// holds it.
func (l *Locker) TryLock(ctx context.Context, key string, ttl time.Duration) (token string, ok bool, err error) {
	var b [16]byte
	_, _ = rand.Read(b[:])
	token = hex.EncodeToString(b[:])
	ok, err = l.rdb.SetNX(ctx, l.prefix+key, token, ttl).Result()
	if err != nil {
		return "", false, fmt.Errorf("redis: lock %s: %w", key, err)
	}
	return token, ok, nil
}

// Unlock releases the lock if token still owns it.
func (l *Locker) Unlock(ctx context.Context, key, token string) error {
	return unlockScript.Run(ctx, l.rdb, []string{l.prefix + key}, token).Err()
}
