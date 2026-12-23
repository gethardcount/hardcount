package pricelist

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// Handler serves the price list routes.
type Handler struct {
	svc *Service
}

// NewHandler returns a Handler that serves svc.
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// Routes returns the sub-router mounted at /v1/price-lists:
//
//	GET  /             — the price lists, with their rates
//	POST /{key}/plans  — make a plan from a list
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Get("/", h.list)
	r.Post("/{key}/plans", h.createPlan)
	return r
}

// PlanRoutes returns the sub-router mounted at /v1/plans/{id}/update-prices:
//
//	POST /         — update the plan from its price list, as a preview listed
//	POST /preview  — what updating the plan from its price list would change
func (h *Handler) PlanRoutes() chi.Router {
	r := chi.NewRouter()
	r.Post("/", h.applyUpdate)
	r.Post("/preview", h.previewUpdate)
	return r
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}
	lists := h.svc.Lists()
	respond.List(w, r, respond.Window(lists, page), len(lists))
}

// CreatePlanRequest is the body of POST /v1/price-lists/{key}/plans.
// markup_percent is a number, or a string that holds one. With providers left
// out, the plan takes every provider of the list.
type CreatePlanRequest struct {
	Name                   string         `json:"name"`
	Code                   string         `json:"code"`
	Currency               string         `json:"currency"`
	MarkupPercent          jsontext.Value `json:"markup_percent,omitzero"`
	Providers              []string       `json:"providers"`
	DefaultForNewCustomers bool           `json:"default_for_new_customers"`
}

func (h *Handler) createPlan(w http.ResponseWriter, r *http.Request) {
	var req CreatePlanRequest
	if !respond.DecodeStrict(w, r, &req) {
		return
	}
	markup, err := readMarkup(req.MarkupPercent)
	if err != nil {
		respond.FromError(w, r, err, "price list")
		return
	}
	plan, err := h.svc.CreatePlan(r.Context(), auth.TenantID(r.Context()), chi.URLParam(r, "key"), CreatePlanInput{
		Name:                   req.Name,
		Code:                   req.Code,
		Currency:               req.Currency,
		MarkupPercent:          markup,
		Providers:              req.Providers,
		DefaultForNewCustomers: req.DefaultForNewCustomers,
	})
	if err != nil {
		// Making the plan the default changes the plan that was it, which can
		// wait for another request's lock. If that wait times out or
		// deadlocks, answer 409: nothing was saved, and the request can be
		// sent again.
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "price list")
		return
	}
	respond.JSON(w, r, http.StatusCreated, plan)
}

// UpdatePricesRequest is the body of POST
// /v1/plans/{id}/update-prices/preview. A field left out takes the value the
// plan has now.
type UpdatePricesRequest struct {
	MarkupPercent jsontext.Value `json:"markup_percent,omitzero"`
	Providers     []string       `json:"providers"`
}

func (h *Handler) previewUpdate(w http.ResponseWriter, r *http.Request) {
	// A preview writes nothing. Say so, or the audit check reports this POST
	// as a change without an audit row.
	audit.MarkSkip(r.Context())
	var req UpdatePricesRequest
	if !respond.DecodeStrict(w, r, &req, respond.EmptyBodyOK) {
		return
	}
	markup, err := readMarkup(req.MarkupPercent)
	if err != nil {
		respond.FromError(w, r, err, "plan")
		return
	}
	preview, err := h.svc.PreviewUpdate(r.Context(), auth.TenantID(r.Context()), chi.URLParam(r, "id"), UpdateOptions{
		MarkupPercent: markup,
		Providers:     req.Providers,
	})
	if err != nil {
		respond.FromError(w, r, err, "plan")
		return
	}
	respond.JSON(w, r, http.StatusOK, preview)
}

// ApplyUpdatePricesRequest is the body of POST /v1/plans/{id}/update-prices:
// the preview's markup and providers, its fingerprint, and when the prices
// apply on a used plan ("next_period", the default, or "from_now").
type ApplyUpdatePricesRequest struct {
	MarkupPercent jsontext.Value `json:"markup_percent,omitzero"`
	Providers     []string       `json:"providers"`
	Fingerprint   string         `json:"fingerprint"`
	Effective     string         `json:"effective"`
}

func (h *Handler) applyUpdate(w http.ResponseWriter, r *http.Request) {
	var req ApplyUpdatePricesRequest
	if !respond.DecodeStrict(w, r, &req) {
		return
	}
	if req.Fingerprint == "" {
		respond.FromError(w, r, errs.Invalid("fingerprint", "send the fingerprint of the preview you are applying"), "plan")
		return
	}
	markup, err := readMarkup(req.MarkupPercent)
	if err != nil {
		respond.FromError(w, r, err, "plan")
		return
	}
	fromNow, err := domain.RequestedFromNow(req.Effective)
	if err != nil {
		respond.RefuseBody(w, r, "effective", err.Error())
		return
	}
	applied, err := h.svc.ApplyUpdate(r.Context(), auth.TenantID(r.Context()), chi.URLParam(r, "id"), UpdateOptions{
		MarkupPercent: markup,
		Providers:     req.Providers,
	}, fromNow, req.Fingerprint)
	if err != nil {
		respond.FromError(w, r, err, "plan")
		return
	}
	respond.JSON(w, r, http.StatusOK, applied)
}

// readMarkup reads markup_percent exactly, from a JSON number or a string. It
// returns nil when the field is left out or null.
func readMarkup(v jsontext.Value) (*decimal.Decimal, error) {
	var text string
	switch v.Kind() {
	case 0, 'n':
		return nil, nil
	case '0':
		text = string(v)
	case '"':
		if err := json.Unmarshal(v, &text); err != nil {
			return nil, errs.Invalid(markupKey, "must be a number, such as 30 or \"12.5\"")
		}
	default:
		return nil, errs.Invalid(markupKey, "must be a number, such as 30 or \"12.5\"")
	}
	d, err := domain.ParseDecimalString(markupKey, text)
	if err == nil {
		d, err = domain.CheckDecimal(markupKey, d, markupLimits)
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}
