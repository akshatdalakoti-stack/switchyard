package httpx

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
)

// sensitiveFields are JSON keys that indicate a client is trying to send raw
// card data. They get a specific error so integrators understand why, and
// their values are never parsed into any struct, logged or stored.
var sensitiveFields = map[string]bool{
	"card_number": true, "cardnumber": true, "pan": true, "number": true,
	"cvv": true, "cvc": true, "cvv2": true, "security_code": true,
	"expiry": true, "exp_month": true, "exp_year": true,
}

// DecodeJSON strictly decodes a JSON request body into dst.
//
// Strict means: Content-Type must be application/json, unknown fields are
// rejected (a typo such as "ammount" is an error, not a silently ignored
// field), and the body must contain exactly one JSON value. Every failure is
// returned as an *apperror.Error with a precise, client-safe message.
func DecodeJSON(c *gin.Context, dst any) error {
	if ct := c.ContentType(); ct != "application/json" {
		return apperror.New(http.StatusUnsupportedMediaType, apperror.CodeUnsupportedMedia,
			"Content-Type must be application/json")
	}

	dec := json.NewDecoder(c.Request.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		return decodeError(err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return apperror.InvalidRequest("request body must contain a single JSON object")
	}
	return nil
}

func decodeError(err error) error {
	var (
		syntaxErr *json.SyntaxError
		typeErr   *json.UnmarshalTypeError
		maxErr    *http.MaxBytesError
	)
	switch {
	case errors.Is(err, io.EOF):
		return apperror.InvalidRequest("request body is required")
	case errors.Is(err, io.ErrUnexpectedEOF):
		return apperror.InvalidRequest("request body is truncated JSON")
	case errors.As(err, &syntaxErr):
		return apperror.InvalidRequest(fmt.Sprintf("malformed JSON at byte %d", syntaxErr.Offset))
	case errors.As(err, &maxErr):
		return apperror.New(http.StatusRequestEntityTooLarge, apperror.CodePayloadTooLarge,
			fmt.Sprintf("request body must not exceed %d bytes", maxErr.Limit))
	case errors.As(err, &typeErr):
		return apperror.Validation(apperror.FieldError{Field: typeErr.Field, Issue: typeIssue(typeErr)})
	}

	// encoding/json reports unknown fields only as a formatted string.
	if field, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		field = strings.Trim(field, `"`)
		leaf := field[strings.LastIndex(field, ".")+1:]
		if sensitiveFields[strings.ToLower(leaf)] {
			return apperror.Validation(apperror.FieldError{
				Field: field,
				Issue: "raw card data is not accepted; send a simulated payment token in payment_method.token",
			})
		}
		return apperror.Validation(apperror.FieldError{Field: field, Issue: "unknown field"})
	}
	return apperror.InvalidRequest("request body could not be decoded")
}

func typeIssue(e *json.UnmarshalTypeError) string {
	switch e.Type.Kind().String() {
	case "int", "int8", "int16", "int32", "int64":
		// encoding/json reports a decimal as Value "number 25.99".
		if strings.HasPrefix(e.Value, "number") {
			return "must be an integer in minor units (e.g. 2599 for 25.99), not a decimal"
		}
		return "must be an integer"
	case "string":
		return "must be a string"
	case "map", "struct":
		return "must be an object"
	case "slice":
		return "must be an array"
	case "bool":
		return "must be a boolean"
	}
	return "has the wrong type"
}
