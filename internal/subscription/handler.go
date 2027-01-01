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

// TenantLocator returns the tenant's billing time zone. Periods start and end
// in it (ADR-058), so they are shown in it too. A failed read is an error,
// never UTC. *billing.Engine implements it.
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

// SetTenantLocator sets where the time zone is read from.
func (h *Handler) SetTenantLocator(l TenantLocator) { h.tzLocator = l }

// tenantLoc returns the tenant's billing time zone.
func (h *Handler) tenantLoc(ctx context.Context, tenantID string) (*time.Location, error) {
	return h.tzLocator.TenantLocation(ctx, tenantID)
}

// stampPeriodDisplay fills in the period as people read it, first day to last
// ("Jun 1 – Jun 30"), in the tenant's billing time zone, so it matches the
// invoice. It does nothing when sub has no current period.
//
// If the time zone cannot be read, the field stays empty, because UTC could
// show the wrong days. One missing display field is not worth failing the read
// for.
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

// respondSub answers with one subscription, its display period filled in.
// Every handler that returns one uses it, so none leaves that field out.
func (h *Handler) respondSub(w http.ResponseWriter, r *http.Request, status int, sub domain.Subscription) {
	h.stampPeriodDisplay(r.Context(), &sub)
	respond.JSON(w, status, sub)
}

func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Get("/", h.list)
	r.Get("/{id}", h.get)

	return r
}

// CustomerPlanRoutes returns the routes under /v1/customers/{id}/plan. POST
// moves the customer to a plan, or gives one to a customer with none. DELETE
// ends it.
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

// movePlan answers with the customer after the move, and the final invoice of
// the plan it ended.
func (h *Handler) movePlan(w http.ResponseWriter, r *http.Request) {
	var input MovePlanInput
	if !respond.DecodeStrict(w, r, &input) {
		return
	}
	change, err := h.svc.MovePlan(r.Context(), auth.TenantID(r.Context()), chi.URLParam(r, "id"), input.PlanID)
	h.respondPlanChange(w, r, change, err)
}

// endPlan answers with the customer after the end, and the final invoice.
func (h *Handler) endPlan(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	change, err := h.svc.EndPlan(r.Context(), auth.TenantID(r.Context()), chi.URLParam(r, "id"))
	h.respondPlanChange(w, r, change, err)
}

func (h *Handler) respondPlanChange(w http.ResponseWriter, r *http.Request, change PlanChange, err error) {
	if err != nil {
		// Answer 409 concurrent_change when the plan changed on both attempts,
		// or when the request lost a deadlock or a lock wait. The client may
		// send it again (ADR-136): the plan did not change, and a period
		// invoiced on the way is not invoiced twice. ErrPeriodMoved gets a
		// message of its own.
		if errors.Is(err, ErrPeriodMoved) {
			err = errs.InvalidState("the customer's plan changed while this change was priced; send the request again").WithCode("concurrent_change")
		}
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "customer")
		return
	}
	respond.JSON(w, http.StatusOK, change)
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}

	// Accept only ?billing=failing, the subscriptions whose last billing
	// attempt failed (ADR-119). Any other value is a 422: ignoring it would
	// list them all, as if all were failing.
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

	respond.List(w, subs, total)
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
