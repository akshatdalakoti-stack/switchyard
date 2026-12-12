package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/fraud"
	"github.com/akshatdalakoti-stack/switchyard/internal/httpx"
)

// FraudService is the subset of *fraud.Store the handlers use.
type FraudService interface {
	Get(ctx context.Context, paymentID uuid.UUID) (fraud.Assessment, error)
	Alerts(ctx context.Context, f fraud.AlertFilter) (fraud.AlertPage, error)
}

type fraudHandler struct {
	svc FraudService
}

// FraudAlertsResponse is one page of fraud alerts.
type FraudAlertsResponse struct {
	Data       []fraud.Alert `json:"data"`
	Pagination Pagination    `json:"pagination"`
} // @name FraudAlerts

type alertCursor struct {
	T  time.Time `json:"t"`
	ID uuid.UUID `json:"id"`
}

// alerts handles GET /api/v1/fraud/alerts.
//
// @Summary      Fraud alerts (MEDIUM and HIGH risk payments)
// @Description  Newest first. Every alert lists the rules that fired, their points and a human-readable reason. HIGH alerts were blocked before reaching a gateway; MEDIUM alerts were processed and await review.
// @Tags         fraud
// @Produce      json
// @Security     BearerAuth
// @Param        level        query     string  false  "Comma-separated: MEDIUM,HIGH"
// @Param        merchant_id  query     string  false  "Merchant ID"
// @Param        customer_id  query     string  false  "Customer ID"
// @Param        since        query     string  false  "RFC 3339 timestamp"
// @Param        limit        query     int     false  "Page size (1-100, default 25)"
// @Param        cursor       query     string  false  "next_cursor from the previous page"
// @Success      200          {object}  FraudAlertsResponse
// @Failure      422          {object}  httpx.ErrorBody
// @Router       /api/v1/fraud/alerts [get]
func (h *fraudHandler) alerts(c *gin.Context) {
	f := fraud.AlertFilter{
		MerchantID: c.Query("merchant_id"),
		CustomerID: c.Query("customer_id"),
		Limit:      25,
	}
	var errs []apperror.FieldError
	if s := c.Query("level"); s != "" {
		for _, part := range strings.Split(s, ",") {
			l := fraud.Level(strings.ToUpper(strings.TrimSpace(part)))
			if l != fraud.LevelMedium && l != fraud.LevelHigh {
				errs = append(errs, apperror.FieldError{Field: "level", Issue: "must be MEDIUM and/or HIGH (LOW-risk payments are not alerts)"})
				break
			}
			f.Levels = append(f.Levels, l)
		}
	}
	if s := c.Query("since"); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			errs = append(errs, apperror.FieldError{Field: "since", Issue: "must be an RFC 3339 timestamp"})
		}
		f.Since = t
	}
	if s := c.Query("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > 100 {
			errs = append(errs, apperror.FieldError{Field: "limit", Issue: "must be between 1 and 100"})
		}
		f.Limit = n
	}
	if s := c.Query("cursor"); s != "" {
		var cur alertCursor
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil || json.Unmarshal(b, &cur) != nil || cur.ID == uuid.Nil {
			errs = append(errs, apperror.FieldError{Field: "cursor", Issue: "is not a valid cursor"})
		}
		f.AfterTime, f.AfterID = cur.T, cur.ID
	}
	if len(errs) > 0 {
		httpx.Error(c, apperror.Validation(errs...))
		return
	}

	page, err := h.svc.Alerts(c.Request.Context(), f)
	if err != nil {
		httpx.Error(c, apperror.Internal(err))
		return
	}
	resp := FraudAlertsResponse{Data: page.Alerts, Pagination: Pagination{Limit: f.Limit, HasMore: page.HasMore}}
	if page.HasMore {
		last := page.Alerts[len(page.Alerts)-1]
		b, _ := json.Marshal(alertCursor{T: last.CreatedAt, ID: last.PaymentID})
		resp.Pagination.NextCursor = base64.RawURLEncoding.EncodeToString(b)
	}
	httpx.JSON(c, http.StatusOK, resp)
}

// assessmentFor returns a payment's fraud assessment, or nil if it has none
// (payments created before screening existed, or screening disabled).
func assessmentFor(ctx context.Context, svc FraudService, id uuid.UUID) (*fraud.Assessment, error) {
	if svc == nil {
		return nil, nil
	}
	a, err := svc.Get(ctx, id)
	if errors.Is(err, fraud.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, apperror.Internal(err)
	}
	return &a, nil
}
