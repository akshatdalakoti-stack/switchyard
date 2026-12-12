package apperror

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
)

func TestFromKeepsAppErrorsThroughWrapping(t *testing.T) {
	t.Parallel()

	base := NotFound("payment")
	wrapped := fmt.Errorf("loading payment: %w", base)

	got := From(wrapped)
	if got != base {
		t.Fatalf("From should unwrap to the original *Error, got %#v", got)
	}
	if got.Status != http.StatusNotFound || got.Code != CodeNotFound {
		t.Errorf("unexpected status/code: %d %s", got.Status, got.Code)
	}
}

func TestFromHidesUnknownErrors(t *testing.T) {
	t.Parallel()

	cause := errors.New(`pq: relation "payments" does not exist`)
	got := From(cause)

	if got.Status != http.StatusInternalServerError || got.Code != CodeInternal {
		t.Fatalf("unknown errors must become 500 INTERNAL_ERROR, got %d %s", got.Status, got.Code)
	}
	if got.Message == cause.Error() {
		t.Error("internal error text must not be used as the client message")
	}
	if !errors.Is(got, cause) {
		t.Error("cause should remain reachable via errors.Is for logging")
	}
}

func TestFromNil(t *testing.T) {
	t.Parallel()

	if From(nil) != nil {
		t.Error("From(nil) should be nil")
	}
}

func TestWrapDoesNotMutateOriginal(t *testing.T) {
	t.Parallel()

	sentinel := Conflict("payment already refunded")
	w := sentinel.Wrap(errors.New("db detail"))

	if sentinel.Err != nil {
		t.Error("Wrap must not modify the receiver; sentinels are shared")
	}
	if w.Err == nil || w.Code != CodeConflict {
		t.Errorf("wrapped error lost data: %#v", w)
	}
}
