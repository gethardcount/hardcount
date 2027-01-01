package billing

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/errs"
)

// CreatePreviewHandler serves POST /v1/invoices/create_preview, which
// estimates a customer's next invoice.
type CreatePreviewHandler struct {
	svc *PreviewService
}

// NewCreatePreviewHandler returns a handler on svc.
func NewCreatePreviewHandler(svc *PreviewService) *CreatePreviewHandler {
	return &CreatePreviewHandler{svc: svc}
}

// Routes returns the route. Mount it at /v1/invoices/create_preview, beside
// /v1/invoices: there, /{id} would take "create_preview" for an invoice's ID,
// but chi prefers the longer path.
func (h *CreatePreviewHandler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Post("/", h.create)
	return r
}

// CreatePreviewWireRequest is the body of POST /v1/invoices/create_preview.
type CreatePreviewWireRequest struct {
	CustomerID string `json:"customer_id"`
}

// create answers with a PreviewResult. Its errors:
//
//   - 400: the body is not valid JSON;
//   - 422: customer_id is missing, or the customer has no plan
//     (customer_has_no_plan);
//   - 404: no such customer.
func (h *CreatePreviewHandler) create(w http.ResponseWriter, r *http.Request) {
	// Say that this POST changes nothing, or the audit check reports it as a
	// change without an audit row. The route table exempts the route too.
	audit.MarkSkip(r.Context())

	tenantID := auth.TenantID(r.Context())

	// Take an empty body as {}, so the error is about customer_id.
	var wire CreatePreviewWireRequest
	if !respond.DecodeStrict(w, r, &wire, respond.EmptyBodyOK) {
		return
	}
	result, err := h.svc.CreatePreview(r.Context(), tenantID, wire.CustomerID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			respond.NotFound(w, r, "customer")
			return
		}
		respond.FromError(w, r, err, "create_preview")
		return
	}

	respond.JSON(w, http.StatusOK, result)
}
