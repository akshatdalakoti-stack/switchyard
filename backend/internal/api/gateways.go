package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/gateway"
	"github.com/akshatdalakoti-stack/switchyard/internal/httpx"
	"github.com/akshatdalakoti-stack/switchyard/internal/routing"
)

// GatewayRouter is the subset of *routing.Router the handlers use.
type GatewayRouter interface {
	Status(referenceAmount int64) []routing.GatewayStatus
	SetSimulation(name string, sim gateway.Simulation) error
}

// GatewayStatsSource provides persisted statistics.
type GatewayStatsSource interface {
	Window(ctx context.Context, window time.Duration) (map[string]*routing.WindowStats, error)
}

type gatewayHandler struct {
	router GatewayRouter
	stats  GatewayStatsSource
}

// GatewayView is one gateway: live routing state plus 24h statistics.
type GatewayView struct {
	routing.GatewayStatus
	Stats24h *routing.WindowStats `json:"stats_24h"`
} // @name Gateway

// GatewaysResponse lists gateways, best-scored first for the reference
// amount.
type GatewaysResponse struct {
	ReferenceAmount int64         `json:"reference_amount"`
	Data            []GatewayView `json:"data"`
} // @name Gateways

// list handles GET /api/v1/gateways.
//
// @Summary      Gateways: routing scores, circuit breakers and 24h statistics
// @Description  live.score is what the router would assign each gateway for a charge of reference_amount (minor units, default 10000): 0.6 x success-rate EWMA + 0.15 x latency headroom + 0.25 x fee headroom. Gateways with an OPEN breaker receive no traffic until their cooldown ends.
// @Tags         gateways
// @Produce      json
// @Security     BearerAuth
// @Param        reference_amount  query     int  false  "Amount used to compare fees (minor units)"
// @Success      200               {object}  GatewaysResponse
// @Router       /api/v1/gateways [get]
func (h *gatewayHandler) list(c *gin.Context) {
	ref := int64(10_000)
	if s := c.Query("reference_amount"); s != "" {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n <= 0 {
			httpx.Error(c, apperror.Validation(apperror.FieldError{Field: "reference_amount", Issue: "must be a positive integer (minor units)"}))
			return
		}
		ref = n
	}

	var stats map[string]*routing.WindowStats
	if h.stats != nil {
		var err error
		if stats, err = h.stats.Window(c.Request.Context(), 24*time.Hour); err != nil {
			httpx.Error(c, apperror.Internal(err))
			return
		}
	}

	resp := GatewaysResponse{ReferenceAmount: ref}
	for _, st := range h.router.Status(ref) {
		v := GatewayView{GatewayStatus: st, Stats24h: stats[st.Name]}
		if v.Stats24h == nil {
			v.Stats24h = &routing.WindowStats{Captured: []routing.CapturedVolume{}}
		}
		resp.Data = append(resp.Data, v)
	}
	httpx.JSON(c, http.StatusOK, resp)
}

// simulate handles PUT /api/v1/gateways/:name/simulation.
//
// @Summary      Inject faults into a simulated gateway (admin)
// @Description  Demonstrates failover: set outage=true and payments keep succeeding through the other gateways while this one's circuit breaker opens. Set it back to false to watch the breaker probe and recover.
// @Tags         gateways
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        name     path      string              true  "Gateway name, e.g. gateway_a"
// @Param        request  body      gateway.Simulation  true  "Fault injection settings"
// @Success      200      {object}  GatewayView
// @Failure      403      {object}  httpx.ErrorBody
// @Failure      404      {object}  httpx.ErrorBody
// @Failure      422      {object}  httpx.ErrorBody
// @Router       /api/v1/gateways/{name}/simulation [put]
func (h *gatewayHandler) simulate(c *gin.Context) {
	var sim gateway.Simulation
	if err := httpx.DecodeJSON(c, &sim); err != nil {
		httpx.Error(c, err)
		return
	}
	name := c.Param("name")
	err := h.router.SetSimulation(name, sim)
	switch {
	case errors.Is(err, routing.ErrUnknownGateway):
		httpx.Error(c, apperror.NotFound("gateway"))
		return
	case errors.Is(err, routing.ErrNotSimulated):
		httpx.Error(c, apperror.Conflict("this gateway does not support fault injection"))
		return
	case err != nil:
		httpx.Error(c, apperror.Validation(apperror.FieldError{Field: "simulation", Issue: err.Error()}))
		return
	}
	for _, st := range h.router.Status(10_000) {
		if st.Name == name {
			httpx.JSON(c, http.StatusOK, GatewayView{GatewayStatus: st})
			return
		}
	}
	httpx.Error(c, apperror.NotFound("gateway"))
}
