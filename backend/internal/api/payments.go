package api

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
	"github.com/akshatdalakoti-stack/switchyard/internal/fraud"
	"github.com/akshatdalakoti-stack/switchyard/internal/httpx"
	"github.com/akshatdalakoti-stack/switchyard/internal/payment"
	"github.com/akshatdalakoti-stack/switchyard/internal/paymethod"
)

// PaymentService is the subset of payment.Service the handlers use. Declared
// here so handler tests can substitute a fake.
type PaymentService interface {
	Create(ctx context.Context, in payment.CreateInput) (payment.Payment, error)
	Get(ctx context.Context, id uuid.UUID) (payment.Payment, error)
	History(ctx context.Context, id uuid.UUID) ([]payment.StatusChange, error)
	List(ctx context.Context, f payment.ListFilter) (payment.Page, error)
	Attempts(ctx context.Context, id uuid.UUID) ([]payment.Attempt, error)
	Refund(ctx context.Context, in payment.RefundInput) (payment.Refund, error)
	Refunds(ctx context.Context, paymentID uuid.UUID) ([]payment.Refund, error)
}

type paymentHandler struct {
	svc   PaymentService
	fraud FraudService
}

// CreatePaymentRequest is the body of POST /api/v1/payments.
type CreatePaymentRequest struct {
	MerchantID string `json:"merchant_id" example:"mch_acme_store"`
	CustomerID string `json:"customer_id" example:"cus_1001"`
	// Amount in minor units of currency: 2599 = 25.99 USD.
	Amount        int64                `json:"amount" example:"2599"`
	Currency      string               `json:"currency" example:"USD"`
	PaymentMethod PaymentMethodRequest `json:"payment_method"`
	Description   string               `json:"description,omitempty" example:"Order #1001"`
	Metadata      map[string]string    `json:"metadata,omitempty"`
} // @name CreatePaymentRequest

// PaymentMethodRequest identifies the simulated instrument to charge.
type PaymentMethodRequest struct {
	Type  string `json:"type" example:"CARD" enums:"CARD,UPI,WALLET,BANK_TRANSFER"`
	Token string `json:"token" example:"tok_visa_success"`
} // @name PaymentMethodRequest

// PaymentResponse is the public representation of a payment.
type PaymentResponse struct {
	ID               string         `json:"id" example:"01938f6e-8a52-7c1e-9d4b-2f6a1c3e5b7d"`
	MerchantID       string         `json:"merchant_id" example:"mch_acme_store"`
	CustomerID       string         `json:"customer_id" example:"cus_1001"`
	Amount           int64          `json:"amount" example:"2599"`
	Currency         string         `json:"currency" example:"USD"`
	Status           string         `json:"status" example:"SUCCESS" enums:"PENDING,PROCESSING,SUCCESS,FAILED,PARTIALLY_REFUNDED,REFUNDED"`
	PaymentMethod    payment.Method `json:"payment_method"`
	FailureCode      string         `json:"failure_code,omitempty" example:"insufficient_funds"`
	FailureMessage   string         `json:"failure_message,omitempty"`
	Gateway          string         `json:"gateway,omitempty" example:"gateway_sim"`
	GatewayReference string         `json:"gateway_reference,omitempty"`
	// Fees charged on capture, in minor units.
	GatewayFee     int64             `json:"gateway_fee" example:"75"`
	PlatformFee    int64             `json:"platform_fee" example:"105"`
	RefundedAmount int64             `json:"refunded_amount" example:"0"`
	Description    string            `json:"description"`
	Metadata       map[string]string `json:"metadata"`
	CreatedBy      string            `json:"created_by,omitempty"`
	Version        int               `json:"version" example:"3"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
	ProcessedAt    *time.Time        `json:"processed_at,omitempty"`
} // @name Payment

// PaymentDetailResponse is a payment plus its audit trail, refunds and fraud
// assessment (null for payments created before screening existed).
type PaymentDetailResponse struct {
	PaymentResponse
	StatusHistory []payment.StatusChange `json:"status_history"`
	Refunds       []RefundResponse       `json:"refunds"`
	Fraud         *fraud.Assessment      `json:"fraud"`
	// Attempts is the routing path: every gateway call, in order.
	Attempts []payment.Attempt `json:"attempts"`
} // @name PaymentDetail

// PaymentListResponse is one page of payments.
type PaymentListResponse struct {
	Data       []PaymentResponse `json:"data"`
	Pagination Pagination        `json:"pagination"`
} // @name PaymentList

// Pagination describes the position within a keyset-paginated list.
type Pagination struct {
	Limit      int    `json:"limit" example:"25"`
	HasMore    bool   `json:"has_more"`
	NextCursor string `json:"next_cursor,omitempty"`
} // @name Pagination

func createdBy(p payment.Payment) string {
	if p.CreatedBy == nil {
		return ""
	}
	return p.CreatedBy.String()
}

func toPaymentResponse(p payment.Payment) PaymentResponse {
	return PaymentResponse{
		ID:               p.ID.String(),
		MerchantID:       p.MerchantID,
		CustomerID:       p.CustomerID,
		Amount:           p.Amount,
		Currency:         p.Currency,
		Status:           string(p.Status),
		PaymentMethod:    p.Method,
		FailureCode:      p.FailureCode,
		FailureMessage:   p.FailureMessage,
		Gateway:          p.Gateway,
		GatewayReference: p.GatewayReference,
		GatewayFee:       p.GatewayFee,
		PlatformFee:      p.PlatformFee,
		RefundedAmount:   p.RefundedAmount,
		Description:      p.Description,
		Metadata:         p.Metadata,
		CreatedBy:        createdBy(p),
		Version:          p.Version,
		CreatedAt:        p.CreatedAt,
		UpdatedAt:        p.UpdatedAt,
		ProcessedAt:      p.ProcessedAt,
	}
}

// create handles POST /api/v1/payments.
//
// A payment that the gateway declines is still a successfully *created*
// resource, so the response is 201 with status FAILED and a failure_code;
// the client inspects the status rather than the HTTP code. 4xx codes are
// reserved for requests that were not accepted at all. If the payment exists
// but another worker currently owns its outcome, the response is 202 with
// status PROCESSING; retrying with the same Idempotency-Key returns the final
// state once it is known.
//
// @Summary      Create and process a payment
// @Description  Validates the request, persists the payment, charges it through the simulated gateway and returns its final state. Declines return 201 with status FAILED. Requires an Idempotency-Key; retries with the same key and body replay the original response (Idempotent-Replayed: true).
// @Tags         payments
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        Idempotency-Key  header    string                true  "Unique per logical payment (e.g. a UUID); reuse it when retrying"
// @Param        request          body      CreatePaymentRequest  true  "Payment to create"
// @Success      201              {object}  PaymentResponse
// @Success      202              {object}  PaymentResponse  "Outcome not final yet; retry with the same key"
// @Failure      400              {object}  httpx.ErrorBody  "Malformed JSON or missing Idempotency-Key"
// @Failure      401              {object}  httpx.ErrorBody
// @Failure      403              {object}  httpx.ErrorBody
// @Failure      409              {object}  httpx.ErrorBody  "Same key still in progress"
// @Failure      413              {object}  httpx.ErrorBody  "Body too large"
// @Failure      415              {object}  httpx.ErrorBody  "Not application/json"
// @Failure      422              {object}  httpx.ErrorBody  "Validation failed or key reused with a different body"
// @Failure      503              {object}  httpx.ErrorBody  "Outcome not yet recorded"
// @Router       /api/v1/payments [post]
func (h *paymentHandler) create(c *gin.Context) {
	var req CreatePaymentRequest
	if err := httpx.DecodeJSON(c, &req); err != nil {
		httpx.Error(c, err)
		return
	}

	ctx := c.Request.Context()
	principal, ok := auth.FromContext(ctx)
	if !ok {
		httpx.Error(c, apperror.New(http.StatusUnauthorized, apperror.CodeUnauthorized, "not authenticated"))
		return
	}

	p, err := h.svc.Create(ctx, payment.CreateInput{
		IdempotencyScope: principal.UserID.String(),
		IdempotencyKey:   c.GetHeader("Idempotency-Key"),
		CreatedBy:        principal.UserID,
		MerchantID:       req.MerchantID,
		CustomerID:       req.CustomerID,
		Amount:           req.Amount,
		Currency:         req.Currency,
		MethodType:       paymethod.Type(req.PaymentMethod.Type),
		Token:            req.PaymentMethod.Token,
		Description:      req.Description,
		Metadata:         req.Metadata,
	})
	if err != nil {
		if p.ID != uuid.Nil {
			// The payment exists even though its outcome is not yet known;
			// tell the client where to look.
			c.Header("Location", "/api/v1/payments/"+p.ID.String())
		}
		httpx.Error(c, err)
		return
	}

	c.Header("Location", "/api/v1/payments/"+p.ID.String())
	status := http.StatusCreated
	if p.Status.InFlight() {
		status = http.StatusAccepted
	}
	httpx.JSON(c, status, toPaymentResponse(p))
}

// get handles GET /api/v1/payments/:id.
//
// @Summary   Get a payment with its status history
// @Tags      payments
// @Produce   json
// @Security  BearerAuth
// @Param    id   path      string  true  "Payment ID (UUID)"
// @Success  200  {object}  PaymentDetailResponse
// @Failure  400  {object}  httpx.ErrorBody
// @Failure  404  {object}  httpx.ErrorBody
// @Router   /api/v1/payments/{id} [get]
func (h *paymentHandler) get(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		httpx.Error(c, apperror.InvalidRequest("payment id must be a UUID"))
		return
	}

	ctx := c.Request.Context()
	p, err := h.svc.Get(ctx, id)
	if err != nil {
		httpx.Error(c, err)
		return
	}
	history, err := h.svc.History(ctx, id)
	if err != nil {
		httpx.Error(c, err)
		return
	}
	refunds, err := h.svc.Refunds(ctx, id)
	if err != nil {
		httpx.Error(c, err)
		return
	}
	rs := make([]RefundResponse, len(refunds))
	for i, r := range refunds {
		rs[i] = toRefundResponse(r)
	}
	assessment, err := assessmentFor(ctx, h.fraud, id)
	if err != nil {
		httpx.Error(c, err)
		return
	}
	attempts, err := h.svc.Attempts(ctx, id)
	if err != nil {
		httpx.Error(c, err)
		return
	}

	httpx.JSON(c, http.StatusOK, PaymentDetailResponse{
		PaymentResponse: toPaymentResponse(p),
		StatusHistory:   history,
		Refunds:         rs,
		Fraud:           assessment,
		Attempts:        attempts,
	})
}

// list handles GET /api/v1/payments.
//
// @Summary      List transaction history
// @Description  Newest first, keyset-paginated. Pass pagination.next_cursor as cursor to get the next page.
// @Tags         payments
// @Produce      json
// @Security     BearerAuth
// @Param        status        query     string  false  "Comma-separated statuses"  example(SUCCESS,FAILED)
// @Param        merchant_id   query     string  false  "Merchant ID"
// @Param        customer_id   query     string  false  "Customer ID"
// @Param        currency      query     string  false  "ISO-4217 code"
// @Param        min_amount    query     int     false  "Minimum amount (minor units)"
// @Param        max_amount    query     int     false  "Maximum amount (minor units)"
// @Param        created_from  query     string  false  "RFC 3339 timestamp (inclusive)"
// @Param        created_to    query     string  false  "RFC 3339 timestamp (inclusive)"
// @Param        q             query     string  false  "Payment ID, customer ID prefix, or description text"
// @Param        limit         query     int     false  "Page size (1-100, default 25)"
// @Param        cursor        query     string  false  "Opaque cursor from the previous page"
// @Success      200           {object}  PaymentListResponse
// @Failure      422           {object}  httpx.ErrorBody
// @Router       /api/v1/payments [get]
func (h *paymentHandler) list(c *gin.Context) {
	f, err := parseListFilter(c)
	if err != nil {
		httpx.Error(c, err)
		return
	}

	page, err := h.svc.List(c.Request.Context(), f)
	if err != nil {
		httpx.Error(c, err)
		return
	}

	resp := PaymentListResponse{
		Data:       make([]PaymentResponse, len(page.Payments)),
		Pagination: Pagination{Limit: f.Limit, HasMore: page.Next != nil},
	}
	if f.Limit == 0 {
		resp.Pagination.Limit = payment.DefaultPageSize
	}
	for i, p := range page.Payments {
		resp.Data[i] = toPaymentResponse(p)
	}
	if page.Next != nil {
		resp.Pagination.NextCursor = page.Next.Encode()
	}
	httpx.JSON(c, http.StatusOK, resp)
}

func parseListFilter(c *gin.Context) (payment.ListFilter, error) {
	var (
		f    payment.ListFilter
		errs []apperror.FieldError
	)
	bad := func(field, issue string) { errs = append(errs, apperror.FieldError{Field: field, Issue: issue}) }

	f.MerchantID = c.Query("merchant_id")
	f.CustomerID = c.Query("customer_id")
	f.Currency = c.Query("currency")
	f.Query = c.Query("q")

	if s := c.Query("status"); s != "" {
		for _, part := range strings.Split(s, ",") {
			if part = strings.ToUpper(strings.TrimSpace(part)); part != "" {
				f.Statuses = append(f.Statuses, payment.Status(part))
			}
		}
	}

	parseInt := func(name string, dst *int64) {
		if s := c.Query(name); s != "" {
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				bad(name, "must be an integer")
				return
			}
			*dst = n
		}
	}
	parseInt("min_amount", &f.MinAmount)
	parseInt("max_amount", &f.MaxAmount)

	var limit int64
	parseInt("limit", &limit)
	f.Limit = int(limit)
	if c.Query("limit") != "" && limit == 0 {
		bad("limit", "must be between 1 and 100")
	}

	parseTime := func(name string, dst *time.Time) {
		if s := c.Query(name); s != "" {
			t, err := time.Parse(time.RFC3339, s)
			if err != nil {
				bad(name, "must be an RFC 3339 timestamp, e.g. 2026-11-30T00:00:00Z")
				return
			}
			*dst = t
		}
	}
	parseTime("created_from", &f.CreatedFrom)
	parseTime("created_to", &f.CreatedTo)

	if s := c.Query("cursor"); s != "" {
		cur, err := payment.DecodeCursor(s)
		if err != nil {
			bad("cursor", "is not a valid pagination cursor")
		} else {
			f.After = cur
		}
	}

	if len(errs) > 0 {
		return f, apperror.Validation(errs...)
	}
	return f, nil
}

// PaymentMethodsResponse lists the simulated payment instruments.
type PaymentMethodsResponse struct {
	Data []paymethod.Instrument `json:"data"`
} // @name PaymentMethods

// listMethods handles GET /api/v1/payment-methods.
//
// @Summary      List simulated payment tokens
// @Description  GoPayCore never accepts card numbers. These tokens stand in for vaulted instruments; each has a fixed, documented outcome.
// @Tags         payments
// @Produce      json
// @Success      200  {object}  PaymentMethodsResponse
// @Router       /api/v1/payment-methods [get]
func listMethods(c *gin.Context) {
	httpx.JSON(c, http.StatusOK, PaymentMethodsResponse{Data: paymethod.All()})
}
