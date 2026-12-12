// Package idempotency makes unsafe API requests (payment creation, refunds)
// safe to retry.
//
// Networks fail in the worst place: after the server has charged the card but
// before the client receives the response. The client cannot tell whether the
// payment happened, so it must be able to retry without charging twice. The
// client sends an Idempotency-Key header (a UUID it generates per logical
// operation) and this package guarantees:
//
//   - The first request with a key runs the handler.
//   - A concurrent duplicate, while the first is still running, gets 409
//     REQUEST_IN_PROGRESS instead of running the handler a second time.
//   - Any later retry gets the first request's response replayed byte-for-byte
//     (with Idempotent-Replayed: true), without touching the payment engine.
//   - The same key with a different request body gets 422
//     IDEMPOTENCY_KEY_REUSED; replaying an unrelated response would be wrong.
//   - If the server crashes mid-request, the key's lease expires and the next
//     retry takes over. The payment engine then finds the payment already
//     created under that key and resumes it instead of creating another.
//
// Keys are scoped to the authenticated principal, so two clients that pick
// the same key never interfere.
package idempotency

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
	"github.com/akshatdalakoti-stack/switchyard/internal/httpx"
	"github.com/akshatdalakoti-stack/switchyard/internal/logger"
)

// Header names.
const (
	HeaderKey      = "Idempotency-Key"
	HeaderReplayed = "Idempotent-Replayed"
)

// Outcome is the result of trying to claim a key.
type Outcome int

const (
	// Started: this request holds the key and must run the handler.
	Started Outcome = iota
	// Replay: the key completed earlier; Record holds the response.
	Replay
	// Mismatch: the key was used for a different request.
	Mismatch
	// InProgress: another request holds the key's lease right now.
	InProgress
)

// Record is a stored response.
type Record struct {
	Status  int
	Body    []byte
	Headers map[string]string
}

// BeginResult is returned by Store.Begin.
type BeginResult struct {
	Outcome Outcome
	Record  Record
}

// Store persists idempotency keys. The PostgreSQL implementation is PGStore.
type Store interface {
	// Begin atomically claims (scope, key) for a request with fingerprint
	// hash, or reports why it cannot.
	Begin(ctx context.Context, scope, key, path, hash string, lease, retention time.Duration) (BeginResult, error)
	// Complete stores the final response; later retries replay it.
	Complete(ctx context.Context, scope, key string, rec Record) error
	// Unlock releases the lease but keeps the key and its fingerprint: the
	// outcome is not final, and the next retry (with the same body) re-runs
	// the handler, which resumes the existing payment.
	Unlock(ctx context.Context, scope, key string) error
	// Release deletes the key. Used when the request was rejected before it
	// had any side effect (validation errors), so the client can correct the
	// request and retry with the same key.
	Release(ctx context.Context, scope, key string) error
	// DeleteExpired removes keys past their retention period.
	DeleteExpired(ctx context.Context, limit int) (int64, error)
}

// Config configures the middleware.
type Config struct {
	Store Store
	// Lease is how long a request may hold a key before another retry may
	// take over. It must exceed the slowest legitimate request (gateway
	// timeout plus database work), otherwise a slow request could be
	// duplicated by an impatient retry.
	Lease time.Duration
	// Retention is how long completed responses remain replayable.
	Retention time.Duration
	// FastLock, if set (Redis), rejects a concurrent duplicate before it
	// reaches PostgreSQL. It is purely an optimisation: if it is unavailable
	// the PostgreSQL claim still provides every guarantee.
	FastLock FastLocker
	// Observe, if set, is told how each keyed request was handled: one of
	// "started", "replayed", "in_progress" or "key_reused" (for metrics).
	Observe func(outcome string)
}

// FastLocker is a short-lived, token-checked lock. *redisx.Locker
// implements it.
type FastLocker interface {
	TryLock(ctx context.Context, key string, ttl time.Duration) (token string, ok bool, err error)
	Unlock(ctx context.Context, key, token string) error
}

// keyPattern accepts UUIDs, ULIDs and most client-generated key formats.
var keyPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{8,255}$`)

// Middleware enforces idempotency on the route it wraps. The route must run
// after authentication, because keys are scoped to the caller. A key is
// required: for an endpoint that moves money, "retry safely" must not be
// optional.
func Middleware(cfg Config) gin.HandlerFunc {
	observe := cfg.Observe
	if observe == nil {
		observe = func(string) {}
	}
	return func(c *gin.Context) {
		key := c.GetHeader(HeaderKey)
		if key == "" {
			httpx.Error(c, apperror.New(http.StatusBadRequest, apperror.CodeIdempotencyKeyRequired,
				"the Idempotency-Key header is required; send a unique value (e.g. a UUID) per payment and reuse it when retrying"))
			return
		}
		if !keyPattern.MatchString(key) {
			httpx.Error(c, apperror.New(http.StatusBadRequest, apperror.CodeIdempotencyKeyInvalid,
				"Idempotency-Key must be 8-255 characters of letters, digits, '_', '-', '.', ':'"))
			return
		}

		ctx := c.Request.Context()
		principal, ok := auth.FromContext(ctx)
		if !ok {
			httpx.Error(c, apperror.New(http.StatusUnauthorized, apperror.CodeUnauthorized, "not authenticated"))
			return
		}
		scope := principal.UserID.String()

		body, err := io.ReadAll(c.Request.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				httpx.Error(c, apperror.New(http.StatusRequestEntityTooLarge, apperror.CodePayloadTooLarge, "request body too large"))
				return
			}
			httpx.Error(c, apperror.InvalidRequest("could not read request body"))
			return
		}
		c.Request.Body = io.NopCloser(bytes.NewReader(body))

		// The concrete path, not the route template: for
		// /payments/:id/refund, refunding two different payments with the
		// same key and body must not count as the same request.
		log := logger.FromContext(ctx).With(slog.String("idempotency_key", key))

		if cfg.FastLock != nil {
			lockKey := "idem:" + scope + ":" + key
			token, ok, err := cfg.FastLock.TryLock(ctx, lockKey, cfg.Lease)
			switch {
			case err != nil:
				log.WarnContext(ctx, "idempotency fast lock unavailable; using PostgreSQL only", slog.Any("error", err))
			case !ok:
				observe("in_progress")
				c.Header("Retry-After", "1")
				httpx.Error(c, apperror.New(http.StatusConflict, apperror.CodeRequestInProgress,
					"a request with this Idempotency-Key is still being processed; retry shortly"))
				return
			default:
				// Released after the outcome is persisted below (defers run
				// last), so the next request sees COMPLETED in PostgreSQL.
				defer func() {
					if err := cfg.FastLock.Unlock(context.WithoutCancel(ctx), lockKey, token); err != nil {
						log.WarnContext(ctx, "idempotency fast lock release failed (expires with its lease)", slog.Any("error", err))
					}
				}()
			}
		}

		path := c.Request.URL.Path
		res, err := cfg.Store.Begin(ctx, scope, key, path, Fingerprint(c.Request.Method, path, body), cfg.Lease, cfg.Retention)
		if err != nil {
			httpx.Error(c, apperror.Unavailable("idempotency check failed; retry the request with the same key", err))
			return
		}

		switch res.Outcome {
		case Replay:
			observe("replayed")
			for k, v := range res.Record.Headers {
				c.Header(k, v)
			}
			c.Header(HeaderReplayed, "true")
			c.Data(res.Record.Status, "application/json; charset=utf-8", res.Record.Body)
			c.Abort()
			log.InfoContext(ctx, "idempotent replay", slog.Int("status", res.Record.Status))
			return
		case Mismatch:
			observe("key_reused")
			httpx.Error(c, apperror.New(http.StatusUnprocessableEntity, apperror.CodeIdempotencyKeyReused,
				"this Idempotency-Key was already used with a different request; use a new key for a new payment"))
			return
		case InProgress:
			observe("in_progress")
			c.Header("Retry-After", "1")
			httpx.Error(c, apperror.New(http.StatusConflict, apperror.CodeRequestInProgress,
				"a request with this Idempotency-Key is still being processed; retry shortly"))
			return
		}

		// Started: run the handler while capturing its response.
		observe("started")
		rec := &recorder{ResponseWriter: c.Writer}
		c.Writer = rec
		c.Next()

		// Persist the outcome even if the client has gone away.
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()

		status := rec.Status()
		var saveErr error
		switch {
		case status == http.StatusAccepted:
			// Not final (payment still processing): allow the retry to
			// re-run and pick up the final state.
			saveErr = cfg.Store.Unlock(fctx, scope, key)
		case status >= 200 && status < 300:
			headers := map[string]string{}
			if loc := rec.Header().Get("Location"); loc != "" {
				headers["Location"] = loc
			}
			saveErr = cfg.Store.Complete(fctx, scope, key, Record{Status: status, Body: rec.buf.Bytes(), Headers: headers})
		case status >= 400 && status < 500 && status != http.StatusConflict && status != http.StatusTooManyRequests:
			// Rejected before any side effect.
			saveErr = cfg.Store.Release(fctx, scope, key)
		default:
			// 5xx (and 409/429): side effects may have happened. Keep the
			// fingerprint so a retry must match, and let it take over.
			saveErr = cfg.Store.Unlock(fctx, scope, key)
		}
		if saveErr != nil {
			// The response is already on the wire. The key stays IN_PROGRESS
			// until its lease expires, after which a retry takes over safely.
			log.ErrorContext(ctx, "failed to persist idempotency outcome", slog.Int("status", status), slog.Any("error", saveErr))
		}
	}
}

// Fingerprint hashes a request so that a reused key with a different request
// can be detected. JSON bodies are canonicalised first (keys sorted,
// insignificant whitespace removed), so a client that re-serialises the same
// payload with different formatting is still recognised as the same request.
func Fingerprint(method, path string, body []byte) string {
	canonical := body
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber() // keep 2599 as written; never round-trip through float64
	var v any
	if err := dec.Decode(&v); err == nil {
		if b, err := json.Marshal(v); err == nil {
			canonical = b
		}
	}
	h := sha256.New()
	h.Write([]byte(method))
	h.Write([]byte{0})
	h.Write([]byte(path))
	h.Write([]byte{0})
	h.Write(canonical)
	return hex.EncodeToString(h.Sum(nil))
}

// recorder copies everything written to the client into buf.
type recorder struct {
	gin.ResponseWriter
	buf bytes.Buffer
}

func (r *recorder) Write(b []byte) (int, error) {
	r.buf.Write(b)
	return r.ResponseWriter.Write(b)
}

func (r *recorder) WriteString(s string) (int, error) {
	r.buf.WriteString(s)
	return r.ResponseWriter.WriteString(s)
}

// RunJanitor deletes expired keys every interval until ctx is cancelled.
func RunJanitor(ctx context.Context, store Store, interval time.Duration, log *slog.Logger) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n, err := store.DeleteExpired(ctx, 1000)
			if err != nil && ctx.Err() == nil {
				log.Warn("idempotency janitor failed", slog.Any("error", err))
			} else if n > 0 {
				log.Info("deleted expired idempotency keys", slog.Int64("count", n))
			}
		}
	}
}
