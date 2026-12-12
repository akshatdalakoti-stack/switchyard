// Package apperror defines the error type that crosses the boundary between
// business logic and the HTTP layer.
//
// Domain packages return *Error values (or wrap them) to say *what* went wrong
// in client-facing terms: a stable machine-readable Code, a human message and
// the HTTP status to use. The underlying cause, which may contain SQL, hostnames
// or other internals, is kept in Err for logging and is never serialised to the
// client.
//
// This package deliberately has no dependency on Gin or net/http handlers so
// that domain code can use it without importing the web framework.
package apperror

import (
	"errors"
	"fmt"
	"net/http"
)

// Code is a stable, documented error identifier. Clients should branch on Code,
// never on Message, which may be reworded.
type Code string

const (
	CodeInvalidRequest   Code = "INVALID_REQUEST"
	CodeValidation       Code = "VALIDATION_FAILED"
	CodeUnauthorized     Code = "UNAUTHORIZED"
	CodeForbidden        Code = "FORBIDDEN"
	CodeNotFound         Code = "NOT_FOUND"
	CodeMethodNotAllowed Code = "METHOD_NOT_ALLOWED"
	CodeConflict         Code = "CONFLICT"
	CodePayloadTooLarge  Code = "PAYLOAD_TOO_LARGE"
	CodeUnsupportedMedia Code = "UNSUPPORTED_MEDIA_TYPE"
	CodeRateLimited      Code = "RATE_LIMITED"
	CodeInternal         Code = "INTERNAL_ERROR"

	// Idempotency errors.
	CodeIdempotencyKeyRequired Code = "IDEMPOTENCY_KEY_REQUIRED"
	CodeIdempotencyKeyInvalid  Code = "IDEMPOTENCY_KEY_INVALID"
	CodeIdempotencyKeyReused   Code = "IDEMPOTENCY_KEY_REUSED"
	CodeRequestInProgress      Code = "REQUEST_IN_PROGRESS"
	CodeUnavailable            Code = "SERVICE_UNAVAILABLE"
)

// FieldError describes one invalid input field.
type FieldError struct {
	Field string `json:"field"`
	Issue string `json:"issue"`
}

// Error is an error with a client-safe description.
type Error struct {
	Status  int
	Code    Code
	Message string
	Details []FieldError
	// Err is the internal cause. It is logged, never returned to clients.
	Err error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.Err)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Err }

// New builds an Error with an explicit status and code.
func New(status int, code Code, message string) *Error {
	return &Error{Status: status, Code: code, Message: message}
}

// Wrap attaches an internal cause to a copy of e.
func (e *Error) Wrap(cause error) *Error {
	cp := *e
	cp.Err = cause
	return &cp
}

// InvalidRequest is for malformed requests (bad JSON, wrong types).
func InvalidRequest(message string) *Error {
	return New(http.StatusBadRequest, CodeInvalidRequest, message)
}

// Validation is for well-formed requests whose values break business rules.
func Validation(fields ...FieldError) *Error {
	return &Error{
		Status:  http.StatusUnprocessableEntity,
		Code:    CodeValidation,
		Message: "request validation failed",
		Details: fields,
	}
}

// NotFound is for a missing resource. resource is a noun such as "payment".
func NotFound(resource string) *Error {
	return New(http.StatusNotFound, CodeNotFound, resource+" not found")
}

// Conflict is for requests that clash with current state.
func Conflict(message string) *Error {
	return New(http.StatusConflict, CodeConflict, message)
}

// Unavailable is for temporary dependency failures; clients may retry.
func Unavailable(message string, cause error) *Error {
	return &Error{Status: http.StatusServiceUnavailable, Code: CodeUnavailable, Message: message, Err: cause}
}

// Internal hides an unexpected failure behind a generic message.
func Internal(cause error) *Error {
	return &Error{
		Status:  http.StatusInternalServerError,
		Code:    CodeInternal,
		Message: "an internal error occurred",
		Err:     cause,
	}
}

// From converts any error into an *Error. Errors that are not (and do not
// wrap) an *Error are treated as internal failures, so unexpected errors can
// never leak their text to a client by accident.
func From(err error) *Error {
	if err == nil {
		return nil
	}
	var ae *Error
	if errors.As(err, &ae) {
		return ae
	}
	return Internal(err)
}
