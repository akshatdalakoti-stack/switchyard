package tests

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/api"
	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
	"github.com/akshatdalakoti-stack/switchyard/internal/routing"
)

func (e *env) gateways() map[string]api.GatewayView {
	e.t.Helper()
	rec := e.request(http.MethodGet, "/api/v1/gateways", "", e.token[auth.RoleViewer], nil)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("gateways: %d %s", rec.Code, rec.Body)
	}
	out := map[string]api.GatewayView{}
	for _, g := range decode[api.GatewaysResponse](e.t, rec).Data {
		out[g.Name] = g
	}
	return out
}

func (e *env) simulate(name, body string, role auth.Role) *httptest.ResponseRecorder {
	return e.request(http.MethodPut, "/api/v1/gateways/"+name+"/simulation", body, e.token[role], nil)
}

func TestPaymentsAreRoutedAndAttemptsRecorded(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, envOptions{router: true})

	p := e.captured(10_000)
	if p.Gateway != "gateway_b" {
		t.Fatalf("with equal health the cheapest gateway should win, got %s", p.Gateway)
	}
	d := e.detail(p.ID)
	if len(d.Attempts) != 1 || d.Attempts[0].Gateway != "gateway_b" || d.Attempts[0].Outcome != payment.AttemptApproved {
		t.Fatalf("attempts = %+v", d.Attempts)
	}

	g := e.gateways()
	if len(g) != 4 || g["gateway_sim"].Routable {
		t.Fatalf("want gateways a/b/c routable plus legacy gateway_sim, got %v", g)
	}
	if st := g["gateway_b"].Stats24h; st.Attempts != 1 || st.Approved != 1 || len(st.Captured) != 1 || st.Captured[0].Amount != 10_000 {
		t.Fatalf("gateway_b stats_24h = %+v", st)
	}
	e.reconcile()
}

// The core Phase 6 scenario: the preferred gateway goes down, payments keep
// succeeding through the others, the failing call is visible in the attempt
// history, and the gateway recovers when the outage ends.
func TestOutageFailsOverToHealthyGateways(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, envOptions{router: true})

	if rec := e.simulate("gateway_b", `{"outage":true}`, auth.RoleAdmin); rec.Code != http.StatusOK {
		t.Fatalf("simulate outage: %d %s", rec.Code, rec.Body)
	}

	var failovers int
	for range 10 {
		p := e.captured(10_000) // fails the test unless every payment succeeds
		if p.Gateway == "gateway_b" {
			t.Fatal("a payment was captured by the gateway that is down")
		}
		d := e.detail(p.ID)
		if len(d.Attempts) == 2 {
			if d.Attempts[0].Gateway != "gateway_b" || d.Attempts[0].Outcome != payment.AttemptError {
				t.Fatalf("unexpected failover path: %+v", d.Attempts)
			}
			failovers++
		}
	}
	if failovers != 1 {
		t.Errorf("failovers = %d, want exactly 1: after one failure gateway_b scores below the others", failovers)
	}

	g := e.gateways()["gateway_b"]
	if g.Simulation == nil || !g.Simulation.Outage || g.Counters.Errors == 0 || g.Stats24h.Errors == 0 {
		t.Fatalf("gateway_b view should show the outage and its errors: %+v", g)
	}
	if g.Live.SuccessRate >= 0.95 {
		t.Errorf("success EWMA should have dropped, got %f", g.Live.SuccessRate)
	}

	// End the outage: the gateway is healthy again (breaker never opened,
	// because routing moved away before 5 failures accumulated).
	if rec := e.simulate("gateway_b", `{"outage":false}`, auth.RoleAdmin); rec.Code != http.StatusOK {
		t.Fatalf("end outage: %d", rec.Code)
	}
	if st := e.gateways()["gateway_b"].Breaker.State; st != routing.Closed {
		t.Errorf("breaker = %s, want CLOSED", st)
	}
	e.reconcile()
}

func TestRefundGoesToTheCapturingGateway(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, envOptions{router: true})

	p := e.captured(5_000)
	// Take the capturing gateway down for *new* charges; refunds still go
	// to it (and fail), they are never re-routed to a gateway that did not
	// capture the funds.
	e.simulate(p.Gateway, `{"outage":true}`, auth.RoleAdmin)
	rec := e.refund(p.ID, uuid.NewString(), `{"amount":1000}`, auth.RoleOperator)
	r := decode[api.RefundResponse](t, rec)
	if r.Status != "FAILED" || r.FailureCode != payment.FailureGatewayError {
		t.Fatalf("refund during the capturing gateway's outage: %+v", r)
	}

	e.simulate(p.Gateway, `{"outage":false}`, auth.RoleAdmin)
	rec = e.refund(p.ID, uuid.NewString(), `{"amount":1000}`, auth.RoleOperator)
	if r := decode[api.RefundResponse](t, rec); r.Status != "SUCCEEDED" {
		t.Fatalf("refund after recovery: %+v", r)
	}
	if d := e.detail(p.ID); d.RefundedAmount != 1_000 {
		t.Fatalf("refunded_amount = %d, want 1000 (the failed refund released its reservation)", d.RefundedAmount)
	}
	e.reconcile()
}

func TestGatewayAPIValidationAndRBAC(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, envOptions{router: true})

	cases := []struct {
		name, gw, body string
		role           auth.Role
		want           int
	}{
		{"operator cannot inject faults", "gateway_a", `{"outage":true}`, auth.RoleOperator, http.StatusForbidden},
		{"viewer cannot inject faults", "gateway_a", `{"outage":true}`, auth.RoleViewer, http.StatusForbidden},
		{"unknown gateway", "gateway_z", `{"outage":true}`, auth.RoleAdmin, http.StatusNotFound},
		{"failure rate above 1", "gateway_a", `{"failure_rate":2}`, auth.RoleAdmin, http.StatusUnprocessableEntity},
		{"negative latency", "gateway_a", `{"extra_latency_ms":-5}`, auth.RoleAdmin, http.StatusUnprocessableEntity},
		{"unknown field", "gateway_a", `{"down":true}`, auth.RoleAdmin, http.StatusUnprocessableEntity},
		{"valid", "gateway_a", `{"failure_rate":0.25,"extra_latency_ms":50}`, auth.RoleAdmin, http.StatusOK},
	}
	for _, c := range cases {
		if rec := e.simulate(c.gw, c.body, c.role); rec.Code != c.want {
			t.Errorf("%s: %d, want %d (%s)", c.name, rec.Code, c.want, rec.Body)
		}
	}
	if sim := e.gateways()["gateway_a"].Simulation; sim == nil || sim.FailureRate != 0.25 || sim.ExtraLatencyMS != 50 {
		t.Fatalf("simulation not applied: %+v", sim)
	}
	if rec := e.request(http.MethodGet, "/api/v1/gateways?reference_amount=-1", "", e.token[auth.RoleViewer], nil); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("negative reference amount: %d", rec.Code)
	}
}
