package recipe

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// Handler serves the recipes HTTP routes. It is thin: it decodes path and
// body parameters, calls Service, and translates errors with
// respond.FromError. All business logic lives in Service, so the handlers
// stay safe to refactor.
type Handler struct {
	svc *Service
}

// NewHandler returns a Handler that serves svc.
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// Routes returns the chi sub-router rooted at /v1/recipes (the parent
// router mounts it). Endpoints:
//
//	GET    /                           — list recipes + per-tenant install state
//	GET    /{key}                      — get one recipe (registry only)
//	POST   /{key}/preview              — render with overrides, no DB
//	POST   /{key}/instantiate          — idempotent apply under one tx
//	POST   /{key}/plans                — one more plan from the list
//	GET    /instances                  — list installed recipes for tenant
//
// There is no uninstall. A recipe is an instantiation event, and the
// objects it creates belong to the operator: plans carry live
// subscriptions, and the catalog is shared reference data. So there is
// nothing an uninstall could safely take back (ADR-085). To retire the
// generated plan, archive it. The badge stays as a true record of what was
// applied, and at which version.
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Get("/", h.list)
	r.Get("/instances", h.listInstances)
	r.Get("/{key}", h.get)
	r.Post("/{key}/preview", h.preview)
	r.Post("/{key}/instantiate", h.instantiate)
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
	tenantID := auth.TenantID(r.Context())
	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}
	// The catalog is built into the binary, read whole and paged here.
	items, err := h.svc.ListRecipes(r.Context(), tenantID)
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "list recipes", "error", err)
		return
	}
	respond.List(w, r, respond.Window(items, page), len(items))
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	key := chi.URLParam(r, "key")
	rec, err := h.svc.GetRecipe(key)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "recipe")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "get recipe", "error", err, "key", key)
		return
	}
	respond.JSON(w, r, http.StatusOK, rec)
}

// PreviewRequest is the POST /preview body. Overrides is open-ended JSON,
// and the recipe's overridable schema limits its values. The service
// validates it against the recipe before rendering. Each value is kept as
// sent, for readOverrides. Providers names the provider blocks to take;
// none named takes them all.
type PreviewRequest struct {
	Overrides map[string]jsontext.Value `json:"overrides"`
	Providers []string                  `json:"providers,omitempty"`
}

// readOverrides decodes the overrides for the service. A JSON number is
// kept as the text it was written in, not read as a float64, so a markup of
// 12.3 prices at 12.3; the service reads it (overrideDecimal).
func readOverrides(raw map[string]jsontext.Value) (map[string]any, error) {
	if raw == nil {
		return nil, nil
	}
	out := make(map[string]any, len(raw))
	for k, v := range raw {
		if v.Kind() == '0' {
			out[k] = jsonNumber(v)
			continue
		}
		var x any
		if err := json.Unmarshal(v, &x); err != nil {
			return nil, errs.Invalid("overrides", fmt.Sprintf("override %q cannot be read: %v", k, err))
		}
		out[k] = x
	}
	return out, nil
}

func (h *Handler) preview(w http.ResponseWriter, r *http.Request) {
	// Read-only: this renders the recipe with overrides and writes nothing.
	// MarkSkip declares that this 2xx changed nothing, so the audit-coverage
	// detector does not report a preview as an uncovered mutation. The
	// route is also exempt(non_mutating_preview) in the registry, so the
	// detector already skips it. The declaration is still required: it is
	// the local declaration that the registry note cites, and the two agree.
	// If the exemption is ever lifted, this call keeps the route from being
	// reported as an uncovered mutation.
	audit.MarkSkip(r.Context())

	key := chi.URLParam(r, "key")
	var req PreviewRequest
	if !respond.DecodeStrict(w, r, &req, respond.EmptyBodyOK) {
		return
	}
	overrides, err := readOverrides(req.Overrides)
	if err != nil {
		respond.FromError(w, r, err, "recipe")
		return
	}
	rec, err := h.svc.Preview(r.Context(), key, req.Providers, overrides)
	if err != nil {
		respond.FromError(w, r, err, "recipe")
		return
	}
	respond.JSON(w, r, http.StatusOK, rec)
}

// InstantiateRequest is the POST /instantiate body. Apply is idempotent
// (ADR-085). Posting an installed recipe again returns the existing
// instance, so there is no force or overwrite option.
// DefaultForNewCustomers gives the recipe's plan the default role.
// Providers names the provider blocks whose prices the plan takes; none
// named takes them all.
type InstantiateRequest struct {
	Overrides              map[string]jsontext.Value `json:"overrides"`
	DefaultForNewCustomers bool                      `json:"default_for_new_customers,omitempty"`
	Providers              []string                  `json:"providers,omitempty"`
}

func (h *Handler) instantiate(w http.ResponseWriter, r *http.Request) {
	c := auth.CallerOf(r.Context())
	_, installer := c.Actor()
	key := chi.URLParam(r, "key")
	var req InstantiateRequest
	if !respond.DecodeStrict(w, r, &req, respond.EmptyBodyOK) {
		return
	}
	overrides, err := readOverrides(req.Overrides)
	if err != nil {
		respond.FromError(w, r, err, "recipe")
		return
	}
	inst, err := h.svc.Instantiate(r.Context(), c.TenantID, key, overrides, InstantiateOptions{
		CreatedBy:              installer,
		DefaultForNewCustomers: req.DefaultForNewCustomers,
		Providers:              req.Providers,
	})
	if err != nil {
		// Answers a lost deadlock or an ended lock wait with 409: taking the
		// default role writes the plan that had it, which can wait behind a
		// write to that plan. The install is one transaction, so nothing was
		// saved (ADR-136).
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "recipe")
		return
	}
	// An install writes its audit row inside the service's coordinator
	// transaction (ADR-090), and that row accounts for the request. An
	// idempotent re-apply installs nothing and emits nothing, because a
	// no-op deserves no record. Service.Instantiate declares that itself,
	// with audit.MarkSkip on the branch where the badge exists.
	respond.JSON(w, r, http.StatusCreated, inst)
}

// PlanRequest is the POST /{key}/plans body: the install's choices, for one
// more plan. Providers left out takes every provider of the list; an empty
// list is refused.
type PlanRequest struct {
	Overrides              map[string]jsontext.Value `json:"overrides"`
	Providers              []string                  `json:"providers"`
	DefaultForNewCustomers bool                      `json:"default_for_new_customers,omitempty"`
}

func (h *Handler) createPlan(w http.ResponseWriter, r *http.Request) {
	var req PlanRequest
	if !respond.DecodeStrict(w, r, &req) {
		return
	}
	overrides, err := readOverrides(req.Overrides)
	if err != nil {
		respond.FromError(w, r, err, "recipe")
		return
	}
	// The plan's audit row is written inside the service's transaction
	// (ADR-090), and accounts for the request.
	plan, err := h.svc.CreatePlan(r.Context(), auth.TenantID(r.Context()), chi.URLParam(r, "key"), overrides, PlanOptions{
		Providers:              req.Providers,
		DefaultForNewCustomers: req.DefaultForNewCustomers,
	})
	if err != nil {
		// Answers a lost deadlock or an ended lock wait with 409, as at
		// install: taking the default role writes the plan that had it. It
		// is one transaction, so nothing was saved (ADR-136).
		respond.FromError(w, r, respond.ConcurrentChangeAsConflict(r, err), "recipe")
		return
	}
	respond.JSON(w, r, http.StatusCreated, plan)
}

// UpdatePricesRequest is the body of POST
// /v1/plans/{id}/update-prices/preview. A field left out takes the plan's
// own, from its record. markup_percent is a number or a string holding one,
// read exactly.
type UpdatePricesRequest struct {
	MarkupPercent jsontext.Value `json:"markup_percent,omitzero"`
	Providers     []string       `json:"providers"`
}

func (h *Handler) previewUpdate(w http.ResponseWriter, r *http.Request) {
	// It writes nothing: the declaration keeps the audit-coverage detector
	// from reporting this POST's 200 as a change with no audit row.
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
// the choices the preview was made with, its fingerprint, and when the
// prices count on a used plan (next_period, the default, or from_now). A
// choice left out takes the plan's own, as in the preview.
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
	// An update writes its audit rows inside the service's transaction
	// (ADR-090), and they account for the request. An update with nothing
	// to change writes nothing; Service.ApplyUpdate declares that itself.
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

// readMarkup reads markup_percent exactly, from a JSON number or a string,
// and returns nil when it was left out or null.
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
		d, err = domain.CheckDecimal(markupKey, d, decimalChoiceLimits)
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

func (h *Handler) listInstances(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}
	// At most one instance per catalog recipe, read whole and paged here.
	instances, err := h.svc.ListInstances(r.Context(), tenantID)
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "list recipe instances", "error", err)
		return
	}
	respond.List(w, r, respond.Window(instances, page), len(instances))
}
