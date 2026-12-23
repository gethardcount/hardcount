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

// CreatePreviewHandler exposes POST /v1/invoices/create_preview. Kept
// distinct from the existing billing.Handler (which owns the engine
// trigger) because this surface composes
// across customer / subscription / pricing — the dependency set is
// materially different and the route lives under /invoices/* rather than
// /billing/*.
type CreatePreviewHandler struct {
	svc *PreviewService
}

// NewCreatePreviewHandler wires a handler around a PreviewService.
func NewCreatePreviewHandler(svc *PreviewService) *CreatePreviewHandler {
	return &CreatePreviewHandler{svc: svc}
}

// CreatePreviewRoutes returns the sub-router. Mount at
// /v1/invoices/create_preview as a sibling of /v1/invoices so chi picks
// the more-specific pattern; the parent /invoices Mount uses /{id}
// patterns that would otherwise capture "create_preview" as an invoice
// ID. Auth is gated by PermInvoiceRead — same level as GET /invoices
// (read-only operation, no DB writes).
func (h *CreatePreviewHandler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Post("/", h.create)
	return r
}

// CreatePreviewWireRequest is the JSON body of POST
// /v1/invoices/create_preview.
type CreatePreviewWireRequest struct {
	CustomerID string `json:"customer_id"`
}

// create handles the POST. JSON body in, PreviewResult out.
//
// Error mapping:
//   - Empty / unparseable body → 400 invalid_request.
//   - customer_id blank → 422 with field=customer_id (errs.Required).
//   - Customer not found → 404.
//   - customer_has_no_plan → 422 with code (no active sub).
func (h *CreatePreviewHandler) create(w http.ResponseWriter, r *http.Request) {
	// Declare that this request changed nothing (audit.MarkSkip): the POST
	// computes an estimate and writes nothing. The AuditCoverage detector
	// then does not count it as a mutation with no audit row. The route table
	// (internal/api/route_table.go) also exempts the route
	// (non_mutating_preview), and its note cites this call. The call stays so
	// the route is still covered if that exemption is lifted. The dashboard's
	// upcoming-invoice card calls this route on every customer page open.
	audit.MarkSkip(r.Context())

	tenantID := auth.TenantID(r.Context())

	// An empty body is a degenerate {}: customer_id is then refused by the
	// service (Required("customer_id")), the same as for {} or an empty
	// customer_id.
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

	respond.JSON(w, r, http.StatusOK, result)
}
