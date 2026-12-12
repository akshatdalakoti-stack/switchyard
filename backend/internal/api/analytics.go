package api

import (
	"context"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/akshatdalakoti-stack/switchyard/internal/analytics"
	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/httpx"
)

// AnalyticsService is the subset of *analytics.Store the handler uses.
type AnalyticsService interface {
	Overview(ctx context.Context, hours int) (analytics.Overview, error)
}

// overview handles GET /api/v1/analytics/overview.
//
// @Summary      Dashboard overview
// @Description  Totals, success rate, processing time, fraud counts, captured volume and fees per currency, an hourly series (every hour present, zero-filled), gateway share and top failure codes for the last `hours` hours.
// @Tags         analytics
// @Produce      json
// @Security     BearerAuth
// @Param        hours  query     int  false  "Window in hours (1-168, default 24)"
// @Success      200    {object}  analytics.Overview
// @Failure      422    {object}  httpx.ErrorBody
// @Router       /api/v1/analytics/overview [get]
func overviewHandler(svc AnalyticsService) gin.HandlerFunc {
	return func(c *gin.Context) {
		hours := 24
		if s := c.Query("hours"); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n < 1 || n > 168 {
				httpx.Error(c, apperror.Validation(apperror.FieldError{Field: "hours", Issue: "must be between 1 and 168"}))
				return
			}
			hours = n
		}
		o, err := svc.Overview(c.Request.Context(), hours)
		if err != nil {
			httpx.Error(c, apperror.Internal(err))
			return
		}
		httpx.JSON(c, http.StatusOK, o)
	}
}
