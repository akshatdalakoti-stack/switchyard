package tests

import (
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/analytics"
	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
)

func TestAnalyticsOverview(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, envOptions{router: true})

	for range 4 {
		e.captured(1_000)
	}
	refunded := e.captured(2_000)
	e.refund(refunded.ID, uuid.NewString(), "", auth.RoleOperator)
	for range 2 {
		e.do(http.MethodPost, "/api/v1/payments", paymentBody("tok_decline_insufficient_funds", 500))
	}

	rec := e.request(http.MethodGet, "/api/v1/analytics/overview?hours=6", "", e.token[auth.RoleViewer], nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("overview: %d %s", rec.Code, rec.Body)
	}
	o := decode[analytics.Overview](t, rec)

	if o.Totals.Payments != 7 || o.Totals.Captured != 5 || o.Totals.Failed != 2 || o.Totals.Refunded != 1 {
		t.Fatalf("totals = %+v", o.Totals)
	}
	if want := 5.0 / 7.0; o.SuccessRate < want-1e-9 || o.SuccessRate > want+1e-9 {
		t.Errorf("success rate = %f, want %f", o.SuccessRate, want)
	}
	if len(o.Hourly) != 6 {
		t.Fatalf("hourly buckets = %d, want 6 (every hour present)", len(o.Hourly))
	}
	var hourlyTotal int64
	for _, h := range o.Hourly {
		hourlyTotal += h.Captured + h.Failed
	}
	if hourlyTotal != 7 {
		t.Errorf("hourly series sums to %d, want 7", hourlyTotal)
	}
	if len(o.Volume) != 1 || o.Volume[0].Captured != 6_000 || o.Volume[0].Refunded != 2_000 || o.Volume[0].PlatformFees == 0 {
		t.Errorf("volume = %+v", o.Volume)
	}
	if len(o.FailureCodes) != 1 || o.FailureCodes[0].Code != "insufficient_funds" || o.FailureCodes[0].Count != 2 {
		t.Errorf("failure codes = %+v", o.FailureCodes)
	}
	var share float64
	for _, g := range o.Gateways {
		share += g.Share
	}
	if len(o.Gateways) == 0 || share < 0.999 || share > 1.001 {
		t.Errorf("gateway shares %+v should sum to 1", o.Gateways)
	}
	if o.AvgProcessingMS <= 0 || o.P95ProcessingMS < o.AvgProcessingMS*0.5 {
		t.Errorf("processing time avg=%f p95=%f", o.AvgProcessingMS, o.P95ProcessingMS)
	}
	if rec := e.request(http.MethodGet, "/api/v1/analytics/overview?hours=0", "", e.token[auth.RoleViewer], nil); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("hours=0: %d, want 422", rec.Code)
	}
}
