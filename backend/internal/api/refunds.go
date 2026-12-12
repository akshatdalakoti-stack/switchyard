package api

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
	"github.com/akshatdalakoti-stack/switchyard/internal/httpx"
	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
)

// RefundRequest is the body of POST /api/v1/payments/{id}/refund.
type RefundRequest struct {
	// Amount in minor units. Omit to refund everything still refundable.
	Amount *int64 `json:"amount,omitempty" example:"1000"`
	Reason string `json:"reason,omitempty" example:"customer returned item"`
} // @name RefundRequest

// RefundResponse is the public representation of a refund.
type RefundResponse struct {
	ID               string     `json:"id"`
	PaymentID        string     `json:"payment_id"`
	Amount           int64      `json:"amount" example:"1000"`
	Currency         string     `json:"currency" example:"USD"`
	Status           string     `json:"status" example:"SUCCEEDED" enums:"PENDING,SUCCEEDED,FAILED"`
	Reason           string     `json:"reason,omitempty"`
	FailureCode      string     `json:"failure_code,omitempty"`
	GatewayReference string     `json:"gateway_reference,omitempty"`
	CreatedBy        string     `json:"created_by,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	ProcessedAt      *time.Time `json:"processed_at,omitempty"`
} // @name Refund

func toRefundResponse(r payment.Refund) RefundResponse {
	out := RefundResponse{
		ID: r.ID.String(), PaymentID: r.PaymentID.String(), Amount: r.Amount, Currency: r.Currency,
		Status: string(r.Status), Reason: r.Reason, FailureCode: r.FailureCode,
		GatewayReference: r.GatewayReference, CreatedAt: r.CreatedAt, ProcessedAt: r.ProcessedAt,
	}
	if r.CreatedBy != nil {
		out.CreatedBy = r.CreatedBy.String()
	}
	return out
}

// refund handles POST /api/v1/payments/:id/refund.
//
// @Summary      Refund a payment (fully or partially)
// @Description  Reserves the amount under a row lock (so concurrent refunds can never exceed the captured amount), returns it through the gateway, then in one transaction marks the refund SUCCEEDED, updates the payment to PARTIALLY_REFUNDED or REFUNDED and posts the refund journal. Omit amount to refund the remainder. Fees are not returned.
// @Tags         payments
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        id               path      string         true  "Payment ID"
// @Param        Idempotency-Key  header    string         true  "Unique per refund; reuse it when retrying"
// @Param        request          body      RefundRequest  false "Amount and reason"
// @Success      201              {object}  RefundResponse "SUCCEEDED, or FAILED at the gateway"
// @Success      202              {object}  RefundResponse "PENDING: outcome not recorded yet; retry with the same key"
// @Failure      404              {object}  httpx.ErrorBody
// @Failure      409              {object}  httpx.ErrorBody "Payment not refundable in its status, or same key in progress"
// @Failure      422              {object}  httpx.ErrorBody "Amount exceeds the refundable remainder"
// @Router       /api/v1/payments/{id}/refund [post]
func (h *paymentHandler) refund(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		httpx.Error(c, apperror.InvalidRequest("payment id must be a UUID"))
		return
	}

	var req RefundRequest
	// An empty body means "refund the remainder".
	if c.Request.ContentLength != 0 {
		if err := httpx.DecodeJSON(c, &req); err != nil {
			httpx.Error(c, err)
			return
		}
	}
	if req.Amount != nil && *req.Amount <= 0 {
		httpx.Error(c, apperror.Validation(apperror.FieldError{Field: "amount", Issue: "must be a positive integer in minor units (omit it to refund the remainder)"}))
		return
	}

	ctx := c.Request.Context()
	principal, ok := auth.FromContext(ctx)
	if !ok {
		httpx.Error(c, apperror.New(http.StatusUnauthorized, apperror.CodeUnauthorized, "not authenticated"))
		return
	}

	in := payment.RefundInput{
		PaymentID:        id,
		Reason:           req.Reason,
		IdempotencyScope: principal.UserID.String(),
		IdempotencyKey:   c.GetHeader("Idempotency-Key"),
		CreatedBy:        principal.UserID,
	}
	if req.Amount != nil {
		in.Amount = *req.Amount
	}

	r, err := h.svc.Refund(ctx, in)
	if err != nil {
		httpx.Error(c, err)
		return
	}
	status := http.StatusCreated
	if r.Status == payment.RefundPending {
		status = http.StatusAccepted
	}
	httpx.JSON(c, status, toRefundResponse(r))
}
