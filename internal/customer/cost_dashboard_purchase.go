package customer

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// PurchasesPerHour is how many purchases one customer can start from their
// cost page: 10 at once, then one every 6 minutes. It limits how many calls to
// the tax provider a leaked link can cause.
const PurchasesPerHour = 10

// TopupStarter starts a purchase of credit that a customer asks for, and
// returns the address of its payment page. internal/api implements it with
// invoice.Service.StartCustomerTopup.
type TopupStarter interface {
	StartCustomerTopup(ctx context.Context, tenantID, customerID string, amountCents int64) (pageURL string, err error)
}

// KeyLimiter counts a request for key. When it refuses, it says how long to
// wait. *ratelimit.Limiter implements it.
type KeyLimiter interface {
	Allow(key string) (wait time.Duration, ok bool)
}

// SetPurchases lets a customer buy credit from their cost page. starter makes
// the top-up, and limit counts each customer's purchases (PurchasesPerHour).
func (h *Handler) SetPurchases(starter TopupStarter, limit KeyLimiter) {
	h.purchases = starter
	h.purchaseLimit = limit
}

// PurchaseRequest is the body of POST
// /v1/public/cost-dashboard/{token}/topups. AmountCents is a pointer, so that
// a missing amount is not taken for 0.
type PurchaseRequest struct {
	AmountCents *int64 `json:"amount_cents"`
}

// PurchaseResponse is its answer: the address where the customer pays.
type PurchaseResponse struct {
	URL string `json:"url"`
}

// startPurchase lets the customer behind the token buy credit, and answers 201
// with the address where they pay. The audit log names the customer.
//
// It refuses, in this order:
//
//   - a body without amount_cents. The body is read first, as on every route.
//   - an unknown token, with 401.
//   - an archived customer, with 409 customer_topup_off.
//   - a customer who has started too many purchases, with 429.
//
// Then StartCustomerTopup may refuse too. Such a purchase has already been
// counted.
func (h *Handler) startPurchase(w http.ResponseWriter, r *http.Request) {
	var body PurchaseRequest
	if !respond.DecodeStrict(w, r, &body) {
		return
	}
	if body.AmountCents == nil {
		respond.FromError(w, r, errs.Required("amount_cents"), "topup")
		return
	}
	token, ok := costDashboardToken(w, r)
	if !ok {
		return
	}
	cust, err := h.svc.GetByCostDashboardToken(r.Context(), token)
	if errors.Is(err, errs.ErrNotFound) {
		respond.Unauthorized(w, r, "invalid cost-dashboard token")
		return
	}
	if err != nil {
		respond.FromError(w, r, err, "topup")
		return
	}
	if cust.Status == domain.CustomerStatusArchived {
		respond.Error(w, r, http.StatusConflict, "customer_topup_off", "This account doesn't sell credit from this link.")
		return
	}
	if wait, ok := h.purchaseLimit.Allow(cust.ID); !ok {
		in := "1 minute"
		if minutes := int(math.Ceil(wait.Minutes())); minutes > 1 {
			in = fmt.Sprintf("%d minutes", minutes)
		}
		respond.RateLimited(w, r, wait, "This link has started too many purchases. Try again in "+in+".")
		return
	}

	// A public route has no mode and no actor. Take both from the customer.
	ctx := postgres.WithLivemode(r.Context(), cust.Livemode)
	ctx = auth.WithCustomerActor(ctx, cust.ID)
	pageURL, err := h.purchases.StartCustomerTopup(ctx, cust.TenantID, cust.ID, *body.AmountCents)
	if err != nil {
		respond.FromError(w, r, err, "topup")
		return
	}
	respond.JSON(w, http.StatusCreated, PurchaseResponse{URL: pageURL})
}
