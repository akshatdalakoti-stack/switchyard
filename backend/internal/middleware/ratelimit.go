package middleware

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
	"github.com/akshatdalakoti-stack/switchyard/internal/httpx"
	"github.com/akshatdalakoti-stack/switchyard/internal/logger"
	"github.com/akshatdalakoti-stack/switchyard/internal/redisx"
)

// Allower is a rate limiter. *redisx.Limiter implements it.
type Allower interface {
	Allow(ctx context.Context, key string, limit int, window time.Duration) (redisx.Result, error)
}

// RateLimit allows each authenticated user `limit` requests per window on
// the routes it wraps, answering 429 with Retry-After beyond that. It must
// run after Authenticate.
//
// If the limiter is unavailable the request is allowed and the outage is
// logged: refusing all payments because Redis is down would turn a cache
// outage into a payments outage.
func RateLimit(l Allower, name string, limit int, window time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		p, ok := auth.FromContext(ctx)
		if !ok {
			c.Next()
			return
		}
		res, err := l.Allow(ctx, "rl:"+name+":"+p.UserID.String(), limit, window)
		if err != nil {
			logger.FromContext(ctx).WarnContext(ctx, "rate limiter unavailable; allowing request", slog.Any("error", err))
			c.Next()
			return
		}
		c.Header("X-RateLimit-Limit", strconv.Itoa(limit))
		c.Header("X-RateLimit-Remaining", strconv.Itoa(res.Remaining()))
		if !res.Allowed {
			c.Header("Retry-After", strconv.Itoa(int(math.Ceil(res.RetryAfter.Seconds()))))
			httpx.Error(c, apperror.New(http.StatusTooManyRequests, apperror.CodeRateLimited,
				"rate limit exceeded: at most "+strconv.Itoa(limit)+" requests per "+window.String()))
			return
		}
		c.Next()
	}
}
