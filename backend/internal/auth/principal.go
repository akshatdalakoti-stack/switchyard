package auth

import (
	"context"

	"github.com/google/uuid"
)

// Principal is the authenticated caller of a request, as asserted by a
// verified access token.
type Principal struct {
	UserID uuid.UUID
	Email  string
	Role   Role
}

// Can reports whether the principal holds permission p.
func (p Principal) Can(perm Permission) bool { return p.Role.Can(perm) }

type principalKey struct{}

// WithPrincipal returns a copy of ctx carrying p (with no session details).
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return WithSession(ctx, Session{Principal: p})
}

// WithSession returns a copy of ctx carrying the authenticated session s.
func WithSession(ctx context.Context, s Session) context.Context {
	return context.WithValue(ctx, principalKey{}, s)
}

// FromContext returns the principal stored in ctx, if any.
func FromContext(ctx context.Context) (Principal, bool) {
	s, ok := ctx.Value(principalKey{}).(Session)
	return s.Principal, ok
}

// SessionFromContext returns the session stored in ctx, if any.
func SessionFromContext(ctx context.Context) (Session, bool) {
	s, ok := ctx.Value(principalKey{}).(Session)
	return s, ok
}
