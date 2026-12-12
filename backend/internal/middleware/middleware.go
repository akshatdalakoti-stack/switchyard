// Package middleware contains the cross-cutting HTTP concerns applied to every
// request: correlation IDs, access logging, panic recovery, body-size limits
// and security headers.
//
// Order matters. The router installs them as:
//
//	RequestID → AccessLog → Recover → SecurityHeaders → BodyLimit → handler
//
// RequestID runs first so that everything after it (including the panic
// handler's error response) can report the same ID. AccessLog wraps Recover so
// a panicking request is still logged with its final 500 status.
package middleware

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/httpx"
	"github.com/akshatdalakoti-stack/switchyard/internal/logger"
	"github.com/akshatdalakoti-stack/switchyard/internal/requestid"
)

// RequestID assigns every request a correlation ID, echoes it in the
// X-Request-ID response header and stores a logger carrying it in the request
// context.
func RequestID(base *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.GetHeader(requestid.Header)
		if !requestid.Valid(id) {
			id = requestid.New()
		}

		ctx := requestid.WithContext(c.Request.Context(), id)
		ctx = logger.WithContext(ctx, base.With(slog.String("request_id", id)))
		c.Request = c.Request.WithContext(ctx)

		c.Header(requestid.Header, id)
		c.Next()
	}
}

// AccessLog writes one structured log line per request after it completes.
// Successful requests to paths in quiet (health probes, metrics scrapes) are
// logged at debug level so that they do not drown out real traffic.
func AccessLog(quiet ...string) gin.HandlerFunc {
	quietSet := make(map[string]struct{}, len(quiet))
	for _, p := range quiet {
		quietSet[p] = struct{}{}
	}

	return func(c *gin.Context) {
		start := time.Now()
		c.Next()

		status := c.Writer.Status()
		level := slog.LevelInfo
		switch {
		case status >= http.StatusInternalServerError:
			level = slog.LevelError
		case status >= http.StatusBadRequest:
			level = slog.LevelWarn
		}
		// Only successful probes are quietened; a 4xx/5xx on a probe path is a
		// misconfigured client or a real fault and should stay visible.
		if _, ok := quietSet[c.Request.URL.Path]; ok && status < http.StatusBadRequest {
			level = slog.LevelDebug
		}

		// FullPath is the route template ("/api/v1/payments/:id"), which keeps
		// log cardinality bounded; it is empty for unmatched routes.
		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}

		ctx := c.Request.Context()
		logger.FromContext(ctx).LogAttrs(ctx, level, "http request",
			slog.String("method", c.Request.Method),
			slog.String("route", route),
			slog.String("path", c.Request.URL.Path),
			slog.Int("status", status),
			slog.Int("bytes", c.Writer.Size()),
			slog.Float64("latency_ms", float64(time.Since(start).Microseconds())/1000),
			slog.String("client_ip", c.ClientIP()),
		)
	}
}

// Recover converts a panic in any later handler into a 500 response with the
// standard error envelope, and logs the panic value with a stack trace. The
// process keeps serving other requests.
func Recover() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			// http.ErrAbortHandler is the documented way to abort a response
			// without logging; let net/http handle it.
			if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				panic(rec)
			}

			ctx := c.Request.Context()
			logger.FromContext(ctx).ErrorContext(ctx, "panic recovered",
				slog.Any("panic", rec),
				slog.String("stack", string(debug.Stack())),
			)

			if c.Writer.Written() {
				// Headers are already on the wire; the best we can do is stop.
				c.Abort()
				return
			}
			httpx.Error(c, apperror.Internal(fmt.Errorf("panic: %v", rec)))
		}()
		c.Next()
	}
}

// SecurityHeaders sets conservative headers suitable for a JSON API that
// handles payment data. Responses must never be cached by intermediaries.
func SecurityHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		h := c.Writer.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		c.Next()
	}
}

// BodyLimit rejects request bodies larger than maxBytes. Requests that
// declare a too-large Content-Length are refused up front with 413; bodies
// without a declared length (chunked) are capped by http.MaxBytesReader, which
// makes the JSON decoder fail once the limit is crossed.
func BodyLimit(maxBytes int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.ContentLength > maxBytes {
			httpx.Error(c, apperror.New(http.StatusRequestEntityTooLarge, apperror.CodePayloadTooLarge,
				fmt.Sprintf("request body must not exceed %d bytes", maxBytes)))
			return
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
		c.Next()
	}
}
