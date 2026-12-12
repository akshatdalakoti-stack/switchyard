// Package httpx holds the Gin-specific helpers shared by handlers and
// middleware: writing JSON, writing the standard error envelope, and logging
// error causes with the request's logger.
//
// Every error response from GoPayCore has the same shape:
//
//	{
//	  "error": {
//	    "code": "VALIDATION_FAILED",
//	    "message": "request validation failed",
//	    "details": [{"field": "amount", "issue": "must be greater than 0"}],
//	    "request_id": "6f1c..."
//	  }
//	}
package httpx

import (
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/logger"
	"github.com/akshatdalakoti-stack/switchyard/internal/requestid"
)

// ErrorBody is the JSON error envelope.
type ErrorBody struct {
	Error ErrorDetail `json:"error"`
}

// ErrorDetail is the content of the error envelope.
type ErrorDetail struct {
	Code      apperror.Code         `json:"code"`
	Message   string                `json:"message"`
	Details   []apperror.FieldError `json:"details,omitempty"`
	RequestID string                `json:"request_id,omitempty"`
}

// JSON writes v with the given status.
func JSON(c *gin.Context, status int, v any) {
	c.JSON(status, v)
}

// Error writes err as the standard error envelope and aborts the handler
// chain. Server-side failures (5xx) are logged with their internal cause;
// client errors are not logged here because the access log already records
// them and they are not actionable for operators.
func Error(c *gin.Context, err error) {
	ae := apperror.From(err)
	if ae == nil {
		ae = apperror.Internal(nil)
	}

	ctx := c.Request.Context()
	if ae.Status >= http.StatusInternalServerError {
		logger.FromContext(ctx).ErrorContext(ctx, "request failed",
			slog.String("code", string(ae.Code)),
			slog.Any("error", ae.Err),
		)
	}

	c.AbortWithStatusJSON(ae.Status, ErrorBody{Error: ErrorDetail{
		Code:      ae.Code,
		Message:   ae.Message,
		Details:   ae.Details,
		RequestID: requestid.FromContext(ctx),
	}})
}
