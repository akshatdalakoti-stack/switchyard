package payment

import (
	"log/slog"
	"os"
	"testing"
)

// Service code logs through slog.Default when no request logger is in the
// context; keep test output readable.
func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.DiscardHandler))
	os.Exit(m.Run())
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }
