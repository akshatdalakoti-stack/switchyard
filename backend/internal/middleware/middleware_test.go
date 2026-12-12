package middleware

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestMain(m *testing.M) {
	gin.SetMode(gin.TestMode)
	m.Run()
}

// accessLogLevel runs one request through RequestID+AccessLog and returns the
// level of the access log line that was written.
func accessLogLevel(t *testing.T, method, path string, status int) string {
	t.Helper()

	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	r := gin.New()
	r.Use(RequestID(log), AccessLog("/health"))
	r.Handle(method, path, func(c *gin.Context) { c.Status(status) })

	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, path, nil))

	var line struct {
		Level     string `json:"level"`
		RequestID string `json:"request_id"`
		Route     string `json:"route"`
	}
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("access log is not one JSON line: %v\n%s", err, buf.String())
	}
	if line.RequestID == "" {
		t.Error("access log line is missing request_id")
	}
	if line.Route != path {
		t.Errorf("route = %q, want the route template %q", line.Route, path)
	}
	return line.Level
}

func TestAccessLogLevels(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		path   string
		status int
		want   string
	}{
		{"normal success", "/api/v1/payments", http.StatusCreated, "INFO"},
		{"client error", "/api/v1/payments", http.StatusUnprocessableEntity, "WARN"},
		{"server error", "/api/v1/payments", http.StatusInternalServerError, "ERROR"},
		{"successful probe is quiet", "/health", http.StatusOK, "DEBUG"},
		{"failed probe stays visible", "/health", http.StatusServiceUnavailable, "ERROR"},
		{"bad probe request stays visible", "/health", http.StatusMethodNotAllowed, "WARN"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := accessLogLevel(t, http.MethodGet, tc.path, tc.status); got != tc.want {
				t.Errorf("level = %s, want %s", got, tc.want)
			}
		})
	}
}
