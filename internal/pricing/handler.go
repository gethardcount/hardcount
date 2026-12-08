package pricing

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// AuditWriter is the narrow audit surface the pricing handler uses.
type AuditWriter interface {
	Log(ctx context.Context, tenantID, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error
}

type Handler struct {
	svc         *Service
	auditLogger AuditWriter
}

func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// SetAuditLogger wires audit on the pricing mutations the handler records
// (plan and meter create, plan PATCH). Price writes and
// meter PATCH record theirs on their own transaction (Service.SetAuditLogger).
func (h *Handler) SetAuditLogger(a AuditWriter) {
	h.auditLogger = a
}

func (h *Handler) MeterRoutes() chi.Router {
	r := chi.NewRouter()
	r.Post("/", h.createMeter)
	r.Get("/", h.listMeters)
	r.Get("/{id}", h.getMeter)
	r.Patch("/{id}", h.updateMeter)
	return r
}

func (h *Handler) PlanRoutes() chi.Router {
	r := chi.NewRouter()
	r.Post("/", h.createPlan)
	r.Get("/", h.listPlans)
	r.Get("/{id}", h.getPlan)
	r.Patch("/{id}", h.updatePlan)
	r.Get("/{id}/prices", h.listPrices)
	r.Post("/{id}/prices", h.addPrice)
	r.Patch("/{id}/prices/{price_id}", h.editPrice)
	r.Delete("/{id}/prices/{price_id}", h.removePrice)
	return r
}

// ---------------------------------------------------------------------------
// Meters
// ---------------------------------------------------------------------------

func (h *Handler) createMeter(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	var input CreateMeterInput
	if !respond.DecodeStrict(w, r, &input) {
		return
	}
	meter, err := h.svc.CreateMeter(r.Context(), tenantID, input)
	if err != nil {
		respond.FromError(w, r, err, "meter")
		return
	}
	if h.auditLogger != nil {
		_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionCreate, "meter", meter.ID, meter.Name, nil)
	}
	respond.JSON(w, r, http.StatusCreated, meter)
}

func (h *Handler) listMeters(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}
	meters, total, err := h.svc.ListMetersPage(r.Context(), tenantID, page.Limit, page.Offset)
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "list meters", "error", err)
		return
	}
	respond.List(w, r, meters, total)
}

func (h *Handler) getMeter(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")
	meter, err := h.svc.GetMeter(r.Context(), tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "meter")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "get meter", "error", err)
		return
	}
	respond.JSON(w, r, http.StatusOK, meter)
}

// updateMeter patches a meter's name or unit.
func (h *Handler) updateMeter(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	var input UpdateMeterInput
	if !respond.DecodeStrict(w, r, &input) {
		return
	}
	meter, err := h.svc.UpdateMeter(r.Context(), tenantID, id, input)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "meter")
		return
	}
	if err != nil {
		respond.FromError(w, r, err, "meter")
		return
	}
	respond.JSON(w, r, http.StatusOK, meter)
}

// ---------------------------------------------------------------------------
// Plans
// ---------------------------------------------------------------------------

// PlanResponse is a plan as GET /v1/plans lists it: the plan and its prices
// from now on.
type PlanResponse struct {
	domain.Plan
	Prices []domain.PlanPrice `json:"prices"`
}

// PlanDetailResponse is one plan as POST, GET and PATCH /v1/plans/{id}
// answer it. It adds whether the plan is used (ADR-130 §5): a price edit
// then waits a period. It also adds the price list that made the plan,
// absent when none did.
type PlanDetailResponse struct {
	PlanResponse
	Used      bool                  `json:"used"`
	PriceList *domain.PlanPriceList `json:"price_list,omitempty"`
}

func pricesOrEmpty(p []domain.PlanPrice) []domain.PlanPrice {
	if p == nil {
		return []domain.PlanPrice{}
	}
	return p
}

func (h *Handler) createPlan(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	var req planRequest
	if !respond.DecodeStrict(w, r, &req) {
		return
	}
	input, err := req.input()
	if err != nil {
		respond.FromError(w, r, err, "plan")
		return
	}
	plan, prices, err := h.svc.CreatePlan(r.Context(), tenantID, input)
	if err != nil {
		respond.FromError(w, r, err, "plan")
		return
	}
	if h.auditLogger != nil {
		_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionCreate, "plan", plan.ID, plan.Name, map[string]any{"prices": len(prices)})
	}
	respond.JSON(w, r, http.StatusCreated, PlanDetailResponse{PlanResponse: PlanResponse{Plan: plan, Prices: pricesOrEmpty(prices)}})
}

func (h *Handler) listPlans(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}
	plans, total, err := h.svc.ListPlansPage(r.Context(), tenantID, page.Limit, page.Offset)
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "list plans", "error", err)
		return
	}
	ids := make([]string, 0, len(plans))
	for _, p := range plans {
		ids = append(ids, p.ID)
	}
	prices, err := h.svc.ListPrices(r.Context(), tenantID, ids)
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "list plans: prices", "error", err)
		return
	}
	out := make([]PlanResponse, 0, len(plans))
	for _, p := range plans {
		out = append(out, PlanResponse{Plan: p, Prices: pricesOrEmpty(prices[p.ID])})
	}
	respond.List(w, r, out, total)
}

func (h *Handler) getPlan(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")
	plan, err := h.svc.GetPlan(r.Context(), tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "plan")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "get plan", "error", err)
		return
	}
	h.respondPlan(w, r, http.StatusOK, tenantID, plan)
}

// respondPlan writes plan with its prices, whether it is used, and the
// price list that made it.
func (h *Handler) respondPlan(w http.ResponseWriter, r *http.Request, status int, tenantID string, plan domain.Plan) {
	prices, err := h.svc.ListPrices(r.Context(), tenantID, []string{plan.ID})
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "get plan: prices", "error", err)
		return
	}
	used, err := h.svc.PlanUsed(r.Context(), tenantID, plan.ID)
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "get plan: used", "error", err)
		return
	}
	list, err := h.svc.PlanPriceList(r.Context(), tenantID, plan.ID)
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "get plan: price list", "error", err)
		return
	}
	respond.JSON(w, r, status, PlanDetailResponse{PlanResponse: PlanResponse{Plan: plan, Prices: pricesOrEmpty(prices[plan.ID])}, Used: used, PriceList: list})
}

func (h *Handler) updatePlan(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	var input UpdatePlanInput
	if !respond.DecodeStrict(w, r, &input) {
		return
	}
	plan, lostDefault, err := h.svc.UpdatePlan(r.Context(), tenantID, id, input)
	if err != nil {
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "plan")
		return
	}
	if h.auditLogger != nil {
		var meta map[string]any
		if input.DefaultForNewCustomers != nil {
			meta = map[string]any{"default_for_new_customers": plan.DefaultForNewCustomers}
		}
		_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionUpdate, "plan", plan.ID, plan.Name, meta)
		// The plan that lost the default role gets its own line, so its
		// history says when new customers stopped starting on it.
		if lostDefault != nil {
			_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionUpdate, "plan", lostDefault.ID, lostDefault.Name,
				map[string]any{"default_for_new_customers": false, "default_moved_to": plan.ID})
		}
	}
	h.respondPlan(w, r, http.StatusOK, tenantID, plan)
}

// ---------------------------------------------------------------------------
// Plan prices
// ---------------------------------------------------------------------------

// PriceWriteResponse is how a price write answers: the price, and when the
// write applies (ADR-130 §5). A removal also says it removed the price.
type PriceWriteResponse struct {
	domain.PlanPrice
	Effective Effective `json:"effective"`
	Removed   bool      `json:"removed,omitempty"`
}

func writeResponse(pw PriceWrite) PriceWriteResponse {
	return PriceWriteResponse{PlanPrice: pw.Price, Effective: pw.Effective, Removed: pw.Removed}
}

func (h *Handler) listPrices(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}
	prices, err := h.svc.ListPlanPrices(r.Context(), tenantID, chi.URLParam(r, "id"))
	if err != nil {
		respond.FromError(w, r, err, "plan")
		return
	}
	// A plan's prices are read whole (the plan's GET answers them too) and
	// paged here.
	respond.List(w, r, respond.Window(pricesOrEmpty(prices), page), len(prices))
}

func (h *Handler) addPrice(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	// Strict: a removed or misspelled field is refused by name, not ignored.
	var req PriceAddRequest
	if !respond.DecodeStrict(w, r, &req) {
		return
	}
	fromNow, err := domain.RequestedFromNow(req.Effective)
	if err != nil {
		respond.RefuseBody(w, r, "effective", err.Error())
		return
	}
	in, err := req.input("")
	if err != nil {
		respond.FromError(w, r, err, "price")
		return
	}
	pw, err := h.svc.AddPrice(r.Context(), tenantID, chi.URLParam(r, "id"), in, fromNow)
	if err != nil {
		respond.FromError(w, r, err, "price")
		return
	}
	respond.JSON(w, r, http.StatusCreated, writeResponse(pw))
}

func (h *Handler) editPrice(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	var req PriceEditRequest
	if !respond.DecodeStrict(w, r, &req) {
		return
	}
	fromNow, err := domain.RequestedFromNow(req.Effective)
	if err != nil {
		respond.RefuseBody(w, r, "effective", err.Error())
		return
	}
	shape, err := req.shape()
	if err != nil {
		respond.FromError(w, r, err, "price")
		return
	}
	pw, err := h.svc.EditPrice(r.Context(), tenantID, chi.URLParam(r, "id"), chi.URLParam(r, "price_id"), shape, fromNow)
	if err != nil {
		respond.FromError(w, r, err, "price")
		return
	}
	respond.JSON(w, r, http.StatusOK, writeResponse(pw))
}

func (h *Handler) removePrice(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	// A DELETE has no body, so the choice is the query's effective.
	fromNow, err := domain.RequestedFromNow(r.URL.Query().Get("effective"))
	if err != nil {
		respond.BadRequest(w, r, err.Error())
		return
	}
	tenantID := auth.TenantID(r.Context())
	pw, err := h.svc.RemovePrice(r.Context(), tenantID, chi.URLParam(r, "id"), chi.URLParam(r, "price_id"), fromNow)
	if err != nil {
		respond.FromError(w, r, err, "price")
		return
	}
	respond.JSON(w, r, http.StatusOK, writeResponse(pw))
}
