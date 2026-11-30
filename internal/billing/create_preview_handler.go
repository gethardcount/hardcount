package billing

import (
	"errors"
	"net/http"
	"time"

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

// CreatePreviewWireRequest is the JSON shape the wire sends. Decoupled
// from CreatePreviewRequest so we can parse RFC 3339 timestamps from the
// body without leaking the time.Time type into the wire contract.
//
// Snake-case keys, struct-tag enforced. Both subscription_id and period
// are optional — service defaults the former to the customer's primary
// active sub and the latter to that sub's current cycle.
type CreatePreviewWireRequest struct {
	CustomerID     string                   `json:"customer_id"`
	SubscriptionID string                   `json:"subscription_id"`
	Period         *createPreviewWirePeriod `json:"period"`
}

// createPreviewWirePeriod is the optional explicit window. Both bounds
// must be supplied together; partial windows are rejected by the service
// layer with a 422.
type createPreviewWirePeriod struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// create handles the POST. JSON body in, PreviewResult out.
//
// Error mapping:
//   - Empty / unparseable body → 400 invalid_request.
//   - customer_id blank → 422 with field=customer_id (errs.Required).
//   - period bounds missing-pair / from >= to / unparseable → 422.
//   - Customer not found / subscription not found → 404.
//   - customer_has_no_subscription → 422 with code (no active sub).
func (h *CreatePreviewHandler) create(w http.ResponseWriter, r *http.Request) {
	// Declare that this request changed nothing (audit.MarkSkip): the POST
	// computes an estimate and writes nothing. The AuditCoverage detector
	// then does not count it as a mutation with no audit row. The route table
	// (internal/api/route_table.go) also exempts the route
	// (non_mutating_preview), and its note cites this call. The call stays so
	// the route is still covered if that exemption is lifted. The dashboard's
	// upcoming-invoice cards call this route on every customer and
	// subscription page open.
	audit.MarkSkip(r.Context())

	tenantID := auth.TenantID(r.Context())

	// An empty body is a degenerate {}: customer_id is then refused by the
	// service (Required("customer_id")), the same as for {} or an empty
	// customer_id.
	var wire CreatePreviewWireRequest
	if !respond.DecodeStrict(w, r, &wire, respond.EmptyBodyOK) {
		return
	}
	req, err := createPreviewRequestFromWire(wire)
	if err != nil {
		respond.FromError(w, r, err, "create_preview")
		return
	}

	result, err := h.svc.CreatePreview(r.Context(), tenantID, req)
	if err != nil {
		// Answer a missing customer or subscription with one 404 that
		// names both: the error does not say which read missed.
		// respond.FromError would name its resource label instead
		// ("create_preview not found").
		if errors.Is(err, errs.ErrNotFound) {
			respond.NotFound(w, r, "customer or subscription")
			return
		}
		respond.FromError(w, r, err, "create_preview")
		return
	}

	respond.JSON(w, r, http.StatusOK, result)
}

// createPreviewRequestFromWire converts the wire timestamps to time.Time.
// Returns DomainError-wrapped failures so the handler's FromError path can
// map them to 422 with the right field.
func createPreviewRequestFromWire(wire CreatePreviewWireRequest) (CreatePreviewRequest, error) {
	out := CreatePreviewRequest{
		CustomerID:     wire.CustomerID,
		SubscriptionID: wire.SubscriptionID,
	}

	if wire.Period != nil {
		from, to, err := parseWirePeriod(*wire.Period)
		if err != nil {
			return CreatePreviewRequest{}, err
		}
		out.Period = CreatePreviewPeriod{From: from, To: to}
	}
	return out, nil
}

// parseWirePeriod turns the JSON period {from, to} into time.Time bounds.
// Empty strings stay zero (service treats both-zero as "use sub's current
// cycle"); any non-empty string must be RFC 3339 or we 422 with a
// field-tagged error so the dashboard can route the message.
func parseWirePeriod(p createPreviewWirePeriod) (time.Time, time.Time, error) {
	var from, to time.Time
	if p.From != "" {
		t, err := time.Parse(time.RFC3339, p.From)
		if err != nil {
			return time.Time{}, time.Time{}, errs.Invalid("period.from", "must be RFC 3339 (e.g. 2026-04-01T00:00:00Z)")
		}
		from = t
	}
	if p.To != "" {
		t, err := time.Parse(time.RFC3339, p.To)
		if err != nil {
			return time.Time{}, time.Time{}, errs.Invalid("period.to", "must be RFC 3339 (e.g. 2026-05-01T00:00:00Z)")
		}
		to = t
	}
	return from, to, nil
}
