package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/config"
	"github.com/akshatdalakoti-stack/switchyard/internal/health"
	"github.com/akshatdalakoti-stack/switchyard/internal/httpx"
	"github.com/akshatdalakoti-stack/switchyard/internal/logger"
	"github.com/akshatdalakoti-stack/switchyard/internal/requestid"
)

func TestMain(m *testing.M) {
	gin.SetMode(gin.TestMode)
	m.Run()
}

func newTestRouter(t *testing.T, reg *health.Registry) *gin.Engine {
	t.Helper()
	if reg == nil {
		reg = health.NewRegistry(time.Second)
	}
	cfg := config.Config{
		Env:     config.EnvTest,
		Service: "gopaycore-test",
		HTTP:    config.HTTPConfig{MaxBodyBytes: 2048},
	}
	return NewRouter(Deps{Config: cfg, Logger: logger.Discard(), Health: reg, Started: time.Now()})
}

func do(r http.Handler, method, path string, body string, headers map[string]string) *httptest.ResponseRecorder {
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func decodeError(t *testing.T, rec *httptest.ResponseRecorder) httpx.ErrorDetail {
	t.Helper()
	var body httpx.ErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not the error envelope: %v\n%s", err, rec.Body.String())
	}
	return body.Error
}

func TestLiveness(t *testing.T) {
	t.Parallel()

	// A failing dependency must not affect liveness.
	reg := health.NewRegistry(time.Second)
	reg.Register("postgres", func(context.Context) error { return errors.New("down") })

	rec := do(newTestRouter(t, reg), http.MethodGet, PathHealthLive, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var body liveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Status != health.StatusUp || body.Service != "gopaycore-test" {
		t.Errorf("unexpected body: %+v", body)
	}
}

func TestHealthReportsComponents(t *testing.T) {
	t.Parallel()

	reg := health.NewRegistry(time.Second)
	reg.Register("postgres", func(context.Context) error { return nil })

	rec := do(newTestRouter(t, reg), http.MethodGet, PathHealth, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
	}

	var body readyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Components["postgres"].Status != health.StatusUp {
		t.Errorf("postgres component missing or down: %+v", body.Components)
	}
}

func TestHealthUnavailableWhenDependencyDown(t *testing.T) {
	t.Parallel()

	reg := health.NewRegistry(time.Second)
	reg.Register("redis", func(context.Context) error { return errors.New("connection refused") })

	rec := do(newTestRouter(t, reg), http.MethodGet, PathHealth, "", nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestHealthUnavailableWhileDraining(t *testing.T) {
	t.Parallel()

	reg := health.NewRegistry(time.Second)
	reg.SetDraining()

	rec := do(newTestRouter(t, reg), http.MethodGet, PathHealth, "", nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 while draining", rec.Code)
	}
}

func TestUnknownRouteReturnsErrorEnvelope(t *testing.T) {
	t.Parallel()

	rec := do(newTestRouter(t, nil), http.MethodGet, "/api/v1/nope", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	e := decodeError(t, rec)
	if e.Code != apperror.CodeNotFound {
		t.Errorf("code = %s, want NOT_FOUND", e.Code)
	}
	if e.RequestID == "" || e.RequestID != rec.Header().Get(requestid.Header) {
		t.Errorf("error body request_id %q should match header %q", e.RequestID, rec.Header().Get(requestid.Header))
	}
}

func TestWrongMethodReturns405(t *testing.T) {
	t.Parallel()

	rec := do(newTestRouter(t, nil), http.MethodDelete, PathHealth, "", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
	if e := decodeError(t, rec); e.Code != apperror.CodeMethodNotAllowed {
		t.Errorf("code = %s", e.Code)
	}
}

func TestRequestIDPropagation(t *testing.T) {
	t.Parallel()
	r := newTestRouter(t, nil)

	t.Run("valid client ID is echoed", func(t *testing.T) {
		const id = "client-req-12345"
		rec := do(r, http.MethodGet, PathHealthLive, "", map[string]string{requestid.Header: id})
		if got := rec.Header().Get(requestid.Header); got != id {
			t.Errorf("X-Request-ID = %q, want %q", got, id)
		}
	})

	t.Run("unsafe client ID is replaced", func(t *testing.T) {
		rec := do(r, http.MethodGet, PathHealthLive, "", map[string]string{requestid.Header: "bad id\" injected"})
		got := rec.Header().Get(requestid.Header)
		if got == "" || strings.Contains(got, " ") || !requestid.Valid(got) {
			t.Errorf("unsafe ID should be replaced by a generated one, got %q", got)
		}
	})

	t.Run("missing ID is generated", func(t *testing.T) {
		rec := do(r, http.MethodGet, PathHealthLive, "", nil)
		if !requestid.Valid(rec.Header().Get(requestid.Header)) {
			t.Errorf("expected a generated request ID, got %q", rec.Header().Get(requestid.Header))
		}
	})
}

func TestPanicIsRecoveredAs500(t *testing.T) {
	t.Parallel()

	r := newTestRouter(t, nil)
	r.GET("/boom", func(*gin.Context) { panic("unexpected nil map") })

	rec := do(r, http.MethodGet, "/boom", "", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	e := decodeError(t, rec)
	if e.Code != apperror.CodeInternal {
		t.Errorf("code = %s", e.Code)
	}
	if strings.Contains(rec.Body.String(), "nil map") {
		t.Error("panic details must not leak to the client")
	}

	// The server keeps working after a panic.
	if rec := do(r, http.MethodGet, PathHealthLive, "", nil); rec.Code != http.StatusOK {
		t.Errorf("router unusable after panic: %d", rec.Code)
	}
}

func TestBodyLimit(t *testing.T) {
	t.Parallel()

	r := newTestRouter(t, nil)
	r.POST("/echo", func(c *gin.Context) {
		var v map[string]any
		if err := c.ShouldBindJSON(&v); err != nil {
			httpx.Error(c, apperror.InvalidRequest("bad body"))
			return
		}
		c.JSON(http.StatusOK, v)
	})

	small := `{"amount": 100}`
	if rec := do(r, http.MethodPost, "/echo", small, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusOK {
		t.Fatalf("small body rejected: %d %s", rec.Code, rec.Body)
	}

	big := `{"pad":"` + strings.Repeat("x", 4096) + `"}`
	rec := do(r, http.MethodPost, "/echo", big, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
	if e := decodeError(t, rec); e.Code != apperror.CodePayloadTooLarge {
		t.Errorf("code = %s", e.Code)
	}
}

func TestSecurityHeaders(t *testing.T) {
	t.Parallel()

	rec := do(newTestRouter(t, nil), http.MethodGet, PathHealthLive, "", nil)
	for header, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"Cache-Control":          "no-store",
		"X-Frame-Options":        "DENY",
	} {
		if got := rec.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
}

func TestClientIPTrustsOnlyConfiguredProxies(t *testing.T) {
	t.Parallel()
	build := func(proxies []string) *gin.Engine {
		cfg := config.Config{Env: config.EnvTest, Service: "t", HTTP: config.HTTPConfig{MaxBodyBytes: 2048, TrustedProxies: proxies}}
		r := NewRouter(Deps{Config: cfg, Logger: logger.Discard(), Health: health.NewRegistry(time.Second), Started: time.Now()})
		r.GET("/ip", func(c *gin.Context) { c.String(http.StatusOK, c.ClientIP()) })
		return r
	}
	ip := func(r http.Handler, remote string) string {
		req := httptest.NewRequest(http.MethodGet, "/ip", nil)
		req.RemoteAddr = remote + ":40000"
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec.Body.String()
	}

	// Default: nobody is trusted, so a client cannot claim another IP.
	if got := ip(build(nil), "198.51.100.4"); got != "198.51.100.4" {
		t.Errorf("untrusted X-Forwarded-For was believed: client IP %q", got)
	}
	// Behind the proxy, the forwarded client IP is used...
	behind := build([]string{"172.30.57.0/24"})
	if got := ip(behind, "172.30.57.10"); got != "203.0.113.9" {
		t.Errorf("client IP via trusted proxy = %q, want 203.0.113.9", got)
	}
	// ...but only when the request really comes from the proxy.
	if got := ip(behind, "198.51.100.4"); got != "198.51.100.4" {
		t.Errorf("X-Forwarded-For from a non-proxy was believed: %q", got)
	}
}
