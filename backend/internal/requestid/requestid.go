// Package requestid generates, validates and propagates request correlation
// IDs.
//
// A request ID ties together every log line, error response and (later) Kafka
// event produced while handling one API call. Clients may supply their own via
// the X-Request-ID header so that IDs line up across system boundaries; values
// that do not look like an ID are replaced, because they end up in logs and
// response headers and must not carry injection payloads.
package requestid

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"regexp"
)

// Header is the HTTP header that carries the request ID in both directions.
const Header = "X-Request-ID"

// validID accepts the characters used by UUIDs, ULIDs and most tracing
// systems. Anything else (spaces, newlines, quotes) is rejected.
var validID = regexp.MustCompile(`^[A-Za-z0-9._-]{8,64}$`)

type ctxKey struct{}

// New returns a random 128-bit ID encoded as 32 hex characters.
func New() string {
	var b [16]byte
	// crypto/rand.Read never returns an error on supported platforms (Go 1.24+
	// crashes the program instead of returning a short read), so the error is
	// intentionally not checked.
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Valid reports whether a client-supplied ID is safe to reuse.
func Valid(id string) bool { return validID.MatchString(id) }

// WithContext returns a copy of ctx carrying id.
func WithContext(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

// FromContext returns the request ID stored in ctx, or "" if there is none.
func FromContext(ctx context.Context) string {
	id, _ := ctx.Value(ctxKey{}).(string)
	return id
}
