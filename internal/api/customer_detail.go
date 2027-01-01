package api

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/subscription"
)

// customerDetailHandler serves the overview on the dashboard's customer page.
// It reads from several packages, so it is here and not in one of them.
type customerDetailHandler struct {
	customers *customer.PostgresStore
	subs      *subscription.PostgresStore
	invoices  *invoice.PostgresStore
}

func newCustomerDetailHandler(customers *customer.PostgresStore, subs *subscription.PostgresStore, invoices *invoice.PostgresStore) *customerDetailHandler {
	return &customerDetailHandler{customers: customers, subs: subs, invoices: invoices}
}

// requireCustomer finds the customer in the path, and answers 404 when there
// is none. Without it, a mistyped ID would look like a customer who has
// nothing.
func (h *customerDetailHandler) requireCustomer(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	tenantID := auth.TenantID(r.Context())
	customerID := chi.URLParam(r, "customer_id")
	if _, err := h.customers.Get(r.Context(), tenantID, customerID); err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			respond.NotFound(w, r, "customer")
		} else {
			respond.InternalError(w, r)
		}
		return "", "", false
	}
	return tenantID, customerID, true
}

// overview returns the customer's active subscription, their 5 newest invoices
// and what they owe. active_subscriptions is a list that holds one at most. A
// failed read is a 500, because an empty list or a zero would look like the
// truth.
func (h *customerDetailHandler) overview(w http.ResponseWriter, r *http.Request) {
	tenantID, customerID, ok := h.requireCustomer(w, r)
	if !ok {
		return
	}

	subs, _, err := h.subs.List(r.Context(), subscription.ListFilter{
		TenantID:   tenantID,
		CustomerID: customerID,
		Status:     "active",
	})
	if err != nil {
		respond.FromError(w, r, fmt.Errorf("list active subscriptions: %w", err), "customer")
		return
	}

	invoices, _, err := h.invoices.List(r.Context(), invoice.ListFilter{
		TenantID:   tenantID,
		CustomerID: customerID,
		Limit:      5,
	})
	if err != nil {
		respond.FromError(w, r, fmt.Errorf("list recent invoices: %w", err), "customer")
		return
	}

	if subs == nil {
		subs = []domain.Subscription{}
	}
	if invoices == nil {
		invoices = []domain.Invoice{}
	}

	// Add up all unpaid invoices, not only the 5 above.
	outstanding, err := h.invoices.GetOutstandingBalance(r.Context(), tenantID, customerID)
	if err != nil {
		respond.FromError(w, r, fmt.Errorf("read outstanding balance: %w", err), "customer")
		return
	}
	if outstanding.ByCurrency == nil {
		outstanding.ByCurrency = []invoice.CurrencyAmount{}
	}

	respond.JSON(w, http.StatusOK, map[string]any{
		"customer_id":          customerID,
		"active_subscriptions": subs,
		"recent_invoices":      invoices,
		"outstanding_balance":  outstanding,
	})
}
