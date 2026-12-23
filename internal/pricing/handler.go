package pricing

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

type Handler struct {
	svc *Service
}

func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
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

// PlanResponse is a plan with its prices, each in its latest version, as GET
// /v1/plans lists it.
type PlanResponse struct {
	domain.Plan
	Prices []domain.PlanPrice `json:"prices"`
}

// PlanDetailResponse is one plan, as POST, GET and PATCH answer it. Used says
// whether a price change waits for the next period. PriceList is the list
// that made the plan, absent when none did.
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

// respondPlan answers with the plan's details (PlanDetailResponse).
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
	plan, err := h.svc.UpdatePlan(r.Context(), tenantID, id, input)
	if err != nil {
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "plan")
		return
	}
	h.respondPlan(w, r, http.StatusOK, tenantID, plan)
}

// PriceWriteResponse answers a price change: the price, and when the change
// applies.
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
	// Read all the prices and take the page from them: there are few.
	respond.List(w, r, respond.Window(pricesOrEmpty(prices), page), len(prices))
}

func (h *Handler) addPrice(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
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
	// A DELETE has no body, so effective is in the query.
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
