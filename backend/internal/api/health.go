package api

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/akshatdalakoti-stack/switchyard/internal/buildinfo"
	"github.com/akshatdalakoti-stack/switchyard/internal/health"
	"github.com/akshatdalakoti-stack/switchyard/internal/httpx"
)

type healthHandler struct {
	registry *health.Registry
	started  time.Time
	service  string
}

// liveResponse is returned by the liveness probe.
type liveResponse struct {
	Status        health.Status  `json:"status"`
	Service       string         `json:"service"`
	Build         buildinfo.Info `json:"build"`
	UptimeSeconds int64          `json:"uptime_seconds"`
}

// readyResponse is returned by the full health report.
type readyResponse struct {
	liveResponse
	Components map[string]health.ComponentResult `json:"components"`
	CheckedAt  time.Time                         `json:"checked_at"`
}

// live answers "is the process running and able to serve HTTP?". It never
// touches dependencies, so a database outage does not make an orchestrator
// restart a perfectly healthy process.
//
// @Summary  Liveness probe
// @Tags     system
// @Produce  json
// @Success  200 {object} liveResponse
// @Router   /health/live [get]
func (h *healthHandler) live(c *gin.Context) {
	httpx.JSON(c, http.StatusOK, h.base(health.StatusUp))
}

// ready answers "should this instance receive traffic?". It runs every
// registered dependency check and returns 503 if any is down or the instance
// is draining for shutdown.
//
// @Summary  Health and readiness report
// @Tags     system
// @Produce  json
// @Success  200 {object} readyResponse
// @Failure  503 {object} readyResponse
// @Router   /health [get]
func (h *healthHandler) ready(c *gin.Context) {
	rep := h.registry.Run(c.Request.Context())

	status := http.StatusOK
	if !rep.Healthy() {
		status = http.StatusServiceUnavailable
	}

	httpx.JSON(c, status, readyResponse{
		liveResponse: h.base(rep.Status),
		Components:   rep.Components,
		CheckedAt:    time.Now().UTC(),
	})
}

func (h *healthHandler) base(s health.Status) liveResponse {
	return liveResponse{
		Status:        s,
		Service:       h.service,
		Build:         buildinfo.Get(),
		UptimeSeconds: int64(time.Since(h.started).Seconds()),
	}
}
