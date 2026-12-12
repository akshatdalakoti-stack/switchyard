package middleware

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
	"github.com/akshatdalakoti-stack/switchyard/internal/httpx"
	"github.com/akshatdalakoti-stack/switchyard/internal/logger"
)

// TokenVerifier authenticates bearer tokens, including whether the session
// is still valid (not signed out, user active). *auth.Service implements it.
type TokenVerifier interface {
	Authenticate(ctx context.Context, token string) (auth.Session, error)
}

// reauthKey holds a function that re-checks the request's token, for
// long-lived requests (the event stream) that outlive a revocation.
const reauthKey = "gopaycore.reauthenticate"

var (
	errNoToken = apperror.New(http.StatusUnauthorized, apperror.CodeUnauthorized,
		"missing bearer token; sign in at POST /api/v1/auth/login")
	errBadToken = apperror.New(http.StatusUnauthorized, apperror.CodeUnauthorized,
		"invalid or expired access token")
)

// Authenticate requires a valid "Authorization: Bearer <token>" header. On
// success it stores the Principal in the request context and adds user_id to
// the request logger, so every later log line says who acted.
func Authenticate(v TokenVerifier) gin.HandlerFunc {
	return func(c *gin.Context) {
		header := c.GetHeader("Authorization")
		scheme, token, ok := strings.Cut(header, " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) == "" {
			c.Header("WWW-Authenticate", `Bearer realm="gopaycore"`)
			httpx.Error(c, errNoToken)
			return
		}

		token = strings.TrimSpace(token)
		sess, err := v.Authenticate(c.Request.Context(), token)
		switch {
		case errors.Is(err, auth.ErrInvalidToken):
			c.Header("WWW-Authenticate", `Bearer realm="gopaycore", error="invalid_token"`)
			httpx.Error(c, errBadToken)
			return
		case err != nil:
			// The session could not be checked (database unavailable):
			// refuse, but as a retryable 503 rather than "sign in again".
			httpx.Error(c, err)
			return
		}
		p := sess.Principal
		c.Set(reauthKey, func(ctx context.Context) error {
			_, err := v.Authenticate(ctx, token)
			return err
		})

		ctx := auth.WithSession(c.Request.Context(), sess)
		ctx = logger.WithContext(ctx, logger.FromContext(ctx).With(
			slog.String("user_id", p.UserID.String()),
			slog.String("role", string(p.Role)),
		))
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

// Require rejects callers that lack permission perm with 403. It must run
// after Authenticate.
func Require(perm auth.Permission) gin.HandlerFunc {
	return func(c *gin.Context) {
		p, ok := auth.FromContext(c.Request.Context())
		if !ok {
			// A route was wired without Authenticate: fail closed.
			httpx.Error(c, errNoToken)
			return
		}
		if !p.Can(perm) {
			httpx.Error(c, apperror.New(http.StatusForbidden, apperror.CodeForbidden,
				"your role ("+string(p.Role)+") does not have permission "+string(perm)))
			return
		}
		c.Next()
	}
}

// Reauthenticate re-checks the request's bearer token, so a long-lived
// request can end once its session is revoked. It returns nil when the
// session is still valid; a request that never passed Authenticate fails.
func Reauthenticate(c *gin.Context) error {
	f, ok := c.Get(reauthKey)
	if !ok {
		return auth.ErrInvalidToken
	}
	check, ok := f.(func(context.Context) error)
	if !ok {
		return auth.ErrInvalidToken
	}
	return check(c.Request.Context())
}
