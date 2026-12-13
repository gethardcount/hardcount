package subscription

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// PlanReader reads a plan: a move checks its status and currency.
type PlanReader interface {
	GetPlan(ctx context.Context, tenantID, id string) (domain.Plan, error)
}

// TenantLocator resolves the tenant's billing timezone, the zone the engine
// computes period boundaries in (ADR-058), so a subscription's period is
// shown in it. *billing.Engine satisfies it (TenantLocation). Optional: when
// unwired (narrow tests) the period is shown in UTC. A wired locator's read
// failure is an error, never UTC (P24).
type TenantLocator interface {
	TenantLocation(ctx context.Context, tenantID string) (*time.Location, error)
}

type Handler struct {
	svc       *Service
	tzLocator TenantLocator
}

func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// SetTenantLocator wires the tenant-billing-timezone resolver (the billing
// engine), the zone a subscription's period is shown in. When unset, UTC.
func (h *Handler) SetTenantLocator(l TenantLocator) { h.tzLocator = l }

// tenantLoc resolves the tenant billing timezone, UTC when unwired.
func (h *Handler) tenantLoc(ctx context.Context, tenantID string) (*time.Location, error) {
	if h.tzLocator == nil {
		return time.UTC, nil
	}
	return h.tzLocator.TenantLocation(ctx, tenantID)
}

// stampPeriodDisplay populates the computed CurrentBillingPeriodDisplay — the
// inclusive human period range ("Jun 1 – Jun 30"), anchored in the org's
// billing timezone (tenantLoc, ADR-077) so the displayed range matches the
// invoice and renders in the one timezone the org bills in. No-op when the sub
// has no current period. Called for every subscription response via respondSub.
//
// A timezone read failure leaves the field empty rather than rendering the
// range in the wrong zone; the response still goes out, since this runs after
// the handler's write has committed.
func (h *Handler) stampPeriodDisplay(ctx context.Context, sub *domain.Subscription) {
	if sub.CurrentBillingPeriodStart != nil && sub.CurrentBillingPeriodEnd != nil {
		loc, err := h.tenantLoc(ctx, sub.TenantID)
		if err != nil {
			slog.WarnContext(ctx, "subscription period display omitted: tenant timezone unreadable",
				"subscription_id", sub.ID, "error", err)
			return
		}
		sub.CurrentBillingPeriodDisplay = domain.FormatInclusivePeriod(
			*sub.CurrentBillingPeriodStart, *sub.CurrentBillingPeriodEnd, loc)
	}
}

// respondSub writes a single subscription as JSON, first stamping the computed
// period-display field. Every handler that returns a subscription goes through
// here so the display can't be forgotten on a new path.
func (h *Handler) respondSub(w http.ResponseWriter, r *http.Request, status int, sub domain.Subscription) {
	h.stampPeriodDisplay(r.Context(), &sub)
	respond.JSON(w, r, status, sub)
}

func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Get("/", h.list)
	r.Get("/{id}", h.get)
	r.Post("/{id}/retry-billing", h.retryBilling)

	return r
}

// CustomerPlanRoutes are a customer's plan, mounted at
// /v1/customers/{id}/plan: POST moves the customer to a plan, or gives one
// to a customer with none, and DELETE ends it.
func (h *Handler) CustomerPlanRoutes() chi.Router {
	r := chi.NewRouter()
	r.Post("/", h.movePlan)
	r.Delete("/", h.endPlan)
	return r
}

// MovePlanInput is the POST /v1/customers/{id}/plan body.
type MovePlanInput struct {
	PlanID string `json:"plan_id"`
}

// movePlan answers the customer after the move, with the final invoice of
// the plan it ended. The service writes the audit rows and the events in
// the move's transaction.
func (h *Handler) movePlan(w http.ResponseWriter, r *http.Request) {
	var input MovePlanInput
	if !respond.DecodeStrict(w, r, &input) {
		return
	}
	change, err := h.svc.MovePlan(r.Context(), auth.TenantID(r.Context()), chi.URLParam(r, "id"), input.PlanID)
	h.respondPlanChange(w, r, change, err)
}

// endPlan answers the customer after the end, with its final invoice.
func (h *Handler) endPlan(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	change, err := h.svc.EndPlan(r.Context(), auth.TenantID(r.Context()), chi.URLParam(r, "id"))
	h.respondPlanChange(w, r, change, err)
}

func (h *Handler) respondPlanChange(w http.ResponseWriter, r *http.Request, change PlanChange, err error) {
	if err != nil {
		// 409 concurrent_change: the plan changed on both attempts while
		// its final bill was priced, or the request lost
		// a deadlock or a lock wait. What commits first is at most an ended
		// period's invoice, which a period close bills once, so the client
		// may send it again (ADR-136). The first says so in its own words.
		if errors.Is(err, ErrPeriodMoved) {
			err = errs.InvalidState("the customer's plan changed while this change was priced; send the request again").WithCode("concurrent_change")
		}
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "customer")
		return
	}
	respond.JSON(w, r, http.StatusOK, change)
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}

	// ?billing=failing lists the subscriptions whose billing is failing
	// (ADR-119). It is a closed set: an unknown value is a 422, never an
	// unfiltered list that looks like "everything is failing".
	billing := r.URL.Query().Get("billing")
	if billing != "" && billing != ListBillingFailing {
		respond.ValidationField(w, r, "billing", `billing must be "failing" when set`)
		return
	}
	// Refuse an unknown ?status= with a 422, as for ?billing=. It would match
	// no row and read as "there are none of those".
	status := r.URL.Query().Get("status")
	switch domain.SubscriptionStatus(status) {
	case "", domain.SubscriptionActive, domain.SubscriptionCanceled:
	default:
		respond.ValidationField(w, r, "status", "status must be one of active, canceled")
		return
	}

	// Refuse a ?sort or ?dir that subscriptionSort does not allow, with a 422
	// that names the allowed values, so the client knows its order was not
	// applied.
	if err := subscriptionSort.Validate(r.URL.Query().Get("sort"), r.URL.Query().Get("dir")); err != nil {
		respond.FromError(w, r, err, "subscription")
		return
	}

	subs, total, err := h.svc.List(r.Context(), ListFilter{
		TenantID:   tenantID,
		CustomerID: r.URL.Query().Get("customer_id"),
		PlanID:     r.URL.Query().Get("plan_id"),
		Status:     status,
		Billing:    billing,
		Search:     strings.TrimSpace(r.URL.Query().Get("search")),
		Limit:      page.Limit,
		Offset:     page.Offset,
		Sort:       r.URL.Query().Get("sort"),
		SortDir:    r.URL.Query().Get("dir"),
	})
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "list subscriptions", "error", err)
		return
	}
	if subs == nil {
		subs = []domain.Subscription{}
	}
	for i := range subs {
		h.stampPeriodDisplay(r.Context(), &subs[i])
	}

	respond.List(w, r, subs, total)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	sub, err := h.svc.Get(r.Context(), tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "subscription")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "get subscription", "error", err)
		return
	}

	h.respondSub(w, r, http.StatusOK, sub)
}

// retryBilling bills now a subscription whose billing is failing or parked
// (parked: the billing run has stopped retrying it) (ADR-119). The service
// clears the saved failure and writes its audit row in one transaction, then
// bills. The handler writes no audit row.
//
// A 200 carries the subscription, invoices_generated and still_due. The
// outcome is one of:
//   - billed, or nothing was left to bill: no billing_failure, still_due is
//     false;
//   - failed again, and the failure was saved: billing_failure is set;
//   - the attempt did not complete and nothing was saved: no
//     billing_failure, still_due is true, and the next billing run attempts
//     it.
//
// A 409 billing_not_failing means there is nothing to retry.
func (h *Handler) retryBilling(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	res, err := h.svc.RetryBilling(r.Context(), tenantID, id)
	if err != nil {
		respond.FromError(w, r, err, "subscription")
		return
	}
	h.stampPeriodDisplay(r.Context(), &res.Subscription)
	respond.JSON(w, r, http.StatusOK, map[string]any{
		"subscription":       res.Subscription,
		"invoices_generated": res.InvoicesGenerated,
		"still_due":          res.StillDue,
	})
}
