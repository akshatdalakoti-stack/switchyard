package api

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/httpx"
	"github.com/akshatdalakoti-stack/switchyard/internal/ledger"
)

// LedgerService is the subset of *ledger.Store the handlers use.
type LedgerService interface {
	Accounts(ctx context.Context, currency string) ([]ledger.Account, error)
	Entries(ctx context.Context, f ledger.EntryFilter) (ledger.EntryPage, error)
	Reconcile(ctx context.Context) (ledger.Report, error)
}

type ledgerHandler struct {
	svc LedgerService
}

// LedgerAccountsResponse lists accounts and balances.
type LedgerAccountsResponse struct {
	Data []ledger.Account `json:"data"`
} // @name LedgerAccounts

// LedgerEntriesResponse is one page of ledger entries.
type LedgerEntriesResponse struct {
	Data       []ledger.Entry `json:"data"`
	Pagination Pagination     `json:"pagination"`
} // @name LedgerEntries

// accounts handles GET /api/v1/ledger/accounts.
//
// @Summary      Ledger accounts and balances
// @Description  Balances are shown in each account's normal direction (assets/expenses debit-normal, liabilities/revenue credit-normal); net is debits minus credits.
// @Tags         ledger
// @Produce      json
// @Security     BearerAuth
// @Param        currency  query     string  false  "ISO-4217 code"
// @Success      200       {object}  LedgerAccountsResponse
// @Router       /api/v1/ledger/accounts [get]
func (h *ledgerHandler) accounts(c *gin.Context) {
	accs, err := h.svc.Accounts(c.Request.Context(), strings.ToUpper(c.Query("currency")))
	if err != nil {
		httpx.Error(c, apperror.Internal(err))
		return
	}
	if accs == nil {
		accs = []ledger.Account{}
	}
	httpx.JSON(c, http.StatusOK, LedgerAccountsResponse{Data: accs})
}

// entries handles GET /api/v1/ledger/entries.
//
// @Summary      Ledger entries (newest first)
// @Tags         ledger
// @Produce      json
// @Security     BearerAuth
// @Param        account     query     string  false  "Account code, e.g. merchant_payable:mch_acme_store"
// @Param        payment_id  query     string  false  "Payment ID"
// @Param        kind        query     string  false  "PAYMENT_CAPTURE or REFUND"
// @Param        currency    query     string  false  "ISO-4217 code"
// @Param        limit       query     int     false  "Page size (1-200, default 50)"
// @Param        cursor      query     string  false  "next_cursor from the previous page"
// @Success      200         {object}  LedgerEntriesResponse
// @Failure      422         {object}  httpx.ErrorBody
// @Router       /api/v1/ledger/entries [get]
func (h *ledgerHandler) entries(c *gin.Context) {
	f := ledger.EntryFilter{
		AccountCode: c.Query("account"),
		Kind:        ledger.JournalKind(strings.ToUpper(c.Query("kind"))),
		Currency:    strings.ToUpper(c.Query("currency")),
		Limit:       50,
	}
	var errs []apperror.FieldError
	if s := c.Query("payment_id"); s != "" {
		id, err := uuid.Parse(s)
		if err != nil {
			errs = append(errs, apperror.FieldError{Field: "payment_id", Issue: "must be a UUID"})
		}
		f.PaymentID = id
	}
	if f.Kind != "" && f.Kind != ledger.KindCapture && f.Kind != ledger.KindRefund {
		errs = append(errs, apperror.FieldError{Field: "kind", Issue: "must be PAYMENT_CAPTURE or REFUND"})
	}
	if s := c.Query("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > 200 {
			errs = append(errs, apperror.FieldError{Field: "limit", Issue: "must be between 1 and 200"})
		}
		f.Limit = n
	}
	if s := c.Query("cursor"); s != "" {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n < 1 {
			errs = append(errs, apperror.FieldError{Field: "cursor", Issue: "is not a valid cursor"})
		}
		f.BeforeID = n
	}
	if len(errs) > 0 {
		httpx.Error(c, apperror.Validation(errs...))
		return
	}

	page, err := h.svc.Entries(c.Request.Context(), f)
	if err != nil {
		httpx.Error(c, apperror.Internal(err))
		return
	}
	resp := LedgerEntriesResponse{Data: page.Entries, Pagination: Pagination{Limit: f.Limit, HasMore: page.HasMore}}
	if resp.Data == nil {
		resp.Data = []ledger.Entry{}
	}
	if page.HasMore {
		resp.Pagination.NextCursor = strconv.FormatInt(page.NextID, 10)
	}
	httpx.JSON(c, http.StatusOK, resp)
}

// reconcile handles GET /api/v1/ledger/reconciliation.
//
// @Summary      Run ledger reconciliation
// @Description  Runs every consistency check (balanced journals, cached balances vs entries, zero trial balance, payments and refunds vs journals) against one consistent snapshot. Returns 200 with ok=false when violations are found.
// @Tags         ledger
// @Produce      json
// @Security     BearerAuth
// @Success      200  {object}  ledger.Report
// @Router       /api/v1/ledger/reconciliation [get]
func (h *ledgerHandler) reconcile(c *gin.Context) {
	rep, err := h.svc.Reconcile(c.Request.Context())
	if err != nil {
		httpx.Error(c, apperror.Internal(err))
		return
	}
	httpx.JSON(c, http.StatusOK, rep)
}
