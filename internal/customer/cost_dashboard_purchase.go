package customer

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// PurchasesPerHour is how fast one customer can start purchases from their
// cost link, whoever holds the link: 10 at once, then one every 6 minutes as
// the bucket refills. It bounds the tax-provider calls a leaked link can
// cause.
const PurchasesPerHour = 10

// TopupStarter starts a purchase of credit the customer asked for from their
// cost link, and returns the address of the top-up's payment page.
// Implemented in internal/api over invoice.Service.StartCustomerTopup, which
// holds the refusals.
type TopupStarter interface {
	StartCustomerTopup(ctx context.Context, tenantID, customerID string, amountCents int64) (pageURL string, err error)
}

// KeyLimiter spends one request from key's bucket and, when it refuses, says
// how long until the next one may pass. Satisfied by
// *middleware.RateLimiter.
type KeyLimiter interface {
	AllowKeyRetry(ctx context.Context, key string) (retryIn time.Duration, allowed bool)
}

// SetPurchases wires POST /v1/public/cost-dashboard/{token}/topups: starter
// makes the top-up, and limit counts each customer's purchases
// (PurchasesPerHour). Without both the route answers 500.
func (h *Handler) SetPurchases(starter TopupStarter, limit KeyLimiter) {
	h.purchases = starter
	h.purchaseLimit = limit
}

// PurchaseRequest is the body of POST /v1/public/cost-dashboard/{token}/topups.
// AmountCents is required: a pointer, so a missing one is told apart from 0.
type PurchaseRequest struct {
	AmountCents *int64 `json:"amount_cents"`
}

// PurchaseResponse is POST /v1/public/cost-dashboard/{token}/topups: the
// address of the top-up's payment page, where the customer pays.
type PurchaseResponse struct {
	URL string `json:"url"`
}

// startPurchase lets the customer behind the token buy credit. It answers
// 201 with the address of the new top-up's payment page. The customer is
// the actor of the top-up's audit row.
//
// In order, it refuses:
//   - a body without a whole amount_cents. The body is read first, as on
//     every route, so a bad body is named whatever the token;
//   - a token that does not resolve: 401, as the read does;
//   - an archived customer: 409 customer_topup_off;
//   - a customer past their purchases for now (PurchasesPerHour): 429.
//
// Then StartCustomerTopup refuses, or makes the top-up. A purchase it
// refuses has already been counted.
func (h *Handler) startPurchase(w http.ResponseWriter, r *http.Request) {
	if h.purchases == nil || h.purchaseLimit == nil {
		respond.FromError(w, r, errors.New("customer purchases not wired (SetPurchases)"), "topup")
		return
	}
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
	if retryIn, allowed := h.purchaseLimit.AllowKeyRetry(r.Context(), "customer-topup:"+cust.TenantID+":"+cust.ID); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(max(int(math.Ceil(retryIn.Seconds())), 1)))
		wait := "1 minute"
		if minutes := int(math.Ceil(retryIn.Minutes())); minutes > 1 {
			wait = fmt.Sprintf("%d minutes", minutes)
		}
		respond.Error(w, r, http.StatusTooManyRequests, "rate_limited", "This link has started too many purchases. Try again in "+wait+".")
		return
	}

	// The token's customer is the mode and the actor: the public route has
	// neither until here.
	ctx := postgres.WithLivemode(r.Context(), cust.Livemode)
	ctx = auth.WithCustomerActor(ctx, cust.ID)
	pageURL, err := h.purchases.StartCustomerTopup(ctx, cust.TenantID, cust.ID, *body.AmountCents)
	if err != nil {
		respond.FromError(w, r, err, "topup")
		return
	}
	respond.JSON(w, r, http.StatusCreated, PurchaseResponse{URL: pageURL})
}
