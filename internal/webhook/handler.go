package webhook

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// AuditLogger writes an audit row.
type AuditLogger interface {
	Log(ctx context.Context, tenantID, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error
}

type Handler struct {
	svc         *Service
	auditLogger AuditLogger
}

func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// SetAuditLogger sets the audit logger. Changing an endpoint, rotating its
// secret and replaying an event are written to the audit log.
func (h *Handler) SetAuditLogger(a AuditLogger) {
	h.auditLogger = a
}

func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Post("/endpoints", h.createEndpoint)
	r.Get("/endpoints", h.listEndpoints)
	r.Get("/endpoints/{id}", h.getEndpoint)
	r.Patch("/endpoints/{id}", h.updateEndpoint)
	r.Delete("/endpoints/{id}", h.deleteEndpoint)
	r.Post("/endpoints/{id}/rotate-secret", h.rotateSecret)
	r.Get("/endpoints/{id}/deliveries", h.listEndpointDeliveries)
	r.Post("/endpoints/{id}/deliveries/{deliveryID}/replay", h.replayDelivery)
	r.Get("/events", h.listEvents)
	return r
}

// EventRoutes serves an event's deliveries and its replay.
func (h *Handler) EventRoutes() chi.Router {
	r := chi.NewRouter()
	r.Get("/{id}/deliveries", h.listDeliveriesEnriched)
	r.Post("/{id}/replay", h.replayEventV2)
	return r
}

// getEndpoint serves GET /endpoints/{id}: one endpoint, for its detail page.
func (h *Handler) getEndpoint(w http.ResponseWriter, r *http.Request) {
	ep, err := h.svc.GetEndpoint(r.Context(), auth.TenantID(r.Context()), chi.URLParam(r, "id"))
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "webhook endpoint")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "get webhook endpoint", "error", err)
		return
	}
	respond.JSON(w, http.StatusOK, ep)
}

func (h *Handler) createEndpoint(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	var input CreateEndpointInput
	if !respond.DecodeStrict(w, r, &input) {
		return
	}

	result, err := h.svc.CreateEndpoint(r.Context(), tenantID, input)
	if err != nil {
		respond.FromError(w, r, err, "webhook_endpoint")
		return
	}

	_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionCreate, "webhook_endpoint", result.Endpoint.ID, result.Endpoint.URL, map[string]any{
		"url":    result.Endpoint.URL,
		"events": result.Endpoint.Events,
	})

	respond.JSON(w, http.StatusCreated, result)
}

func (h *Handler) listEndpoints(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}

	// A tenant's endpoints are read whole (every dispatch reads the same
	// list) and paged here.
	endpoints, err := h.svc.ListEndpoints(r.Context(), tenantID)
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "list webhook endpoints", "error", err)
		return
	}
	respond.List(w, respond.Window(endpoints, page), len(endpoints))
}

func (h *Handler) deleteEndpoint(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	err := h.svc.DeleteEndpoint(r.Context(), tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "endpoint")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		return
	}

	_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionDelete, "webhook_endpoint", id, "", nil)

	respond.JSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// updateEndpoint changes an endpoint's URL, description, events or active
// flag. The signing secret stays the same.
func (h *Handler) updateEndpoint(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	var input UpdateEndpointInput
	if !respond.DecodeStrict(w, r, &input) {
		return
	}

	ep, err := h.svc.UpdateEndpoint(r.Context(), tenantID, id, input)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "webhook endpoint")
		return
	}
	if err != nil {
		respond.FromError(w, r, err, "webhook_endpoint")
		return
	}

	_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionUpdate, "webhook_endpoint", id, "", map[string]any{
		"url": ep.URL, "active": ep.Active, "events": ep.Events,
	})

	respond.JSON(w, http.StatusOK, ep)
}

func (h *Handler) rotateSecret(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	id := chi.URLParam(r, "id")

	result, err := h.svc.RotateSecret(r.Context(), tenantID, id)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "webhook endpoint")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "rotate webhook secret", "error", err)
		return
	}

	// Leave the secret out: whoever reads the log could sign events with it.
	_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionRotate, "webhook_endpoint", id, "", nil)

	respond.JSON(w, http.StatusOK, result)
}

func (h *Handler) listEvents(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}

	events, total, err := h.svc.ListEvents(r.Context(), tenantID, page.Limit, page.Offset)
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "list webhook events", "error", err)
		return
	}
	ids := make([]string, len(events))
	for i, e := range events {
		ids[i] = e.ID
	}
	statuses, err := h.svc.EventDeliveryStatuses(r.Context(), tenantID, ids)
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "list webhook events: delivery statuses", "error", err)
		return
	}
	rows := make([]EventRow, len(events))
	for i, e := range events {
		rows[i] = EventRow{
			WebhookEvent:   e,
			CustomerID:     domain.WebhookEventCustomerID(e.EventType, e.Payload),
			DeliveryStatus: cmp.Or(statuses[e.ID], "no_endpoints"),
		}
	}
	respond.List(w, rows, total)
}

// EventRow is an event in the list, with its customer (empty for an event
// about none) and where its deliveries stand: no_endpoints when no endpoint
// listened for it.
type EventRow struct {
	domain.WebhookEvent
	CustomerID     string `json:"customer_id,omitempty"`
	DeliveryStatus string `json:"delivery_status"`
}

// replayEventV2 sends an event again to every endpoint that listens for it,
// and answers with the ReplayResult.
func (h *Handler) replayEventV2(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	eventID := chi.URLParam(r, "id")

	res, err := h.svc.Replay(r.Context(), tenantID, eventID)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "webhook event")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "replay webhook event v2", "error", err)
		return
	}
	_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionUpdate, "webhook_event", res.EventID, "", map[string]any{
		"action":    "replayed",
		"replay_of": res.ReplayOf,
	})
	respond.JSON(w, http.StatusOK, res)
}

// EndpointDeliveryView is one row in the list of an endpoint's deliveries. It
// names the event, because the page is about one endpoint.
// TestWireShape_EndpointDeliveries checks the JSON names.
type EndpointDeliveryView struct {
	ID        string `json:"id"`
	EventID   string `json:"event_id"`
	EventType string `json:"event_type"`
	// IsReplay is true for a delivery that an operator sent again.
	IsReplay        bool       `json:"is_replay"`
	ReplayOfEventID string     `json:"replay_of_event_id,omitempty"`
	Status          string     `json:"status"`
	StatusCode      int        `json:"status_code"`
	AttemptCount    int        `json:"attempt_count"`
	ResponseBody    string     `json:"response_body"`
	Error           string     `json:"error"`
	CreatedAt       time.Time  `json:"created_at"`
	CompletedAt     *time.Time `json:"completed_at"`
	NextRetryAt     *time.Time `json:"next_retry_at"`
}

// listEndpointDeliveries serves GET /endpoints/{id}/deliveries: one page of an
// endpoint's deliveries. A deleted endpoint answers 404, because an empty list
// would look as if all were well.
func (h *Handler) listEndpointDeliveries(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	endpointID := chi.URLParam(r, "id")
	page, ok := respond.ParsePage(w, r)
	if !ok {
		return
	}

	deliveries, total, err := h.svc.ListEndpointDeliveries(r.Context(), tenantID, endpointID, page.Limit, page.Offset)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "webhook endpoint")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "list endpoint deliveries", "error", err)
		return
	}

	out := make([]EndpointDeliveryView, 0, len(deliveries))
	for _, d := range deliveries {
		out = append(out, EndpointDeliveryView{
			ID:              d.ID,
			EventID:         d.WebhookEventID,
			EventType:       d.EventType,
			IsReplay:        d.EventReplayOfID != "",
			ReplayOfEventID: d.EventReplayOfID,
			Status:          string(d.Status),
			StatusCode:      d.HTTPStatusCode,
			AttemptCount:    d.AttemptCount,
			ResponseBody:    d.ResponseBody,
			Error:           d.ErrorMessage,
			CreatedAt:       d.CreatedAt,
			CompletedAt:     d.CompletedAt,
			NextRetryAt:     d.NextRetryAt,
		})
	}

	respond.List(w, out, total)
}

// replayDelivery serves POST /endpoints/{id}/deliveries/{deliveryID}/replay:
// it sends one delivery again, to its own endpoint only. Other endpoints do
// not get the event twice.
func (h *Handler) replayDelivery(w http.ResponseWriter, r *http.Request) {
	if !respond.NoBody(w, r) {
		return
	}
	tenantID := auth.TenantID(r.Context())
	endpointID := chi.URLParam(r, "id")
	deliveryID := chi.URLParam(r, "deliveryID")

	res, err := h.svc.ReplayDelivery(r.Context(), tenantID, endpointID, deliveryID)
	if err != nil {
		respond.FromError(w, r, err, "webhook_delivery")
		return
	}

	_ = h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionUpdate, "webhook_delivery", deliveryID, "", map[string]any{
		"action":          "replayed_to_endpoint",
		"endpoint_id":     endpointID,
		"replay_event_id": res.EventID,
		"new_delivery_id": res.DeliveryID,
		"replay_of":       res.ReplayOf,
	})

	respond.JSON(w, http.StatusOK, res)
}

// DeliveryView is one delivery in an event's timeline: its number, status,
// latest answer and times. TestWireShape_WebhookEventDeliveries checks the
// JSON names.
type DeliveryView struct {
	ID      string `json:"id"`
	EventID string `json:"event_id"`
	// EndpointURL and EndpointDescription tell a person which endpoint this
	// was. They are there also when it has been deleted since.
	EndpointID          string     `json:"endpoint_id"`
	EndpointURL         string     `json:"endpoint_url"`
	EndpointDescription string     `json:"endpoint_description"`
	AttemptNo           int        `json:"attempt_no"`
	Status              string     `json:"status"`
	StatusCode          int        `json:"status_code"`
	ResponseBody        string     `json:"response_body"`
	Error               string     `json:"error"`
	AttemptedAt         time.Time  `json:"attempted_at"`
	CompletedAt         *time.Time `json:"completed_at"`
	NextRetryAt         *time.Time `json:"next_retry_at"`
	IsReplay            bool       `json:"is_replay"`
	ReplayEventID       string     `json:"replay_event_id"`
}

// DeliveriesResponse is an event's timeline. RootEventID is the original
// event, also when the request named a replay of it.
type DeliveriesResponse struct {
	RootEventID string         `json:"root_event_id"`
	Deliveries  []DeliveryView `json:"deliveries"`
}

// listDeliveriesEnriched serves GET /v1/webhook_events/{id}/deliveries: the
// deliveries of the original event and of every resend of it, in one
// timeline, oldest first.
func (h *Handler) listDeliveriesEnriched(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())
	eventID := chi.URLParam(r, "id")

	// Find the original event. The request may name a replay, and the timeline
	// must show the whole history.
	root, err := h.svc.GetEvent(r.Context(), tenantID, eventID)
	if errors.Is(err, errs.ErrNotFound) {
		respond.NotFound(w, r, "webhook event")
		return
	}
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "list deliveries: get event", "error", err)
		return
	}
	rootID := root.ID
	if root.ReplayOfEventID != nil && *root.ReplayOfEventID != "" {
		rootID = *root.ReplayOfEventID
	}

	deliveries, err := h.svc.ListDeliveries(r.Context(), tenantID, rootID)
	if err != nil {
		respond.InternalError(w, r)
		slog.ErrorContext(r.Context(), "list deliveries", "error", err)
		return
	}

	out := make([]DeliveryView, 0, len(deliveries))
	for i, d := range deliveries {
		view := DeliveryView{
			ID:                  d.ID,
			EventID:             d.WebhookEventID,
			EndpointID:          d.WebhookEndpointID,
			EndpointURL:         d.EndpointURL,
			EndpointDescription: d.EndpointDescription,
			AttemptNo:           i + 1,
			Status:              string(d.Status),
			StatusCode:          d.HTTPStatusCode,
			ResponseBody:        d.ResponseBody,
			Error:               d.ErrorMessage,
			AttemptedAt:         d.CreatedAt,
			CompletedAt:         d.CompletedAt,
			NextRetryAt:         d.NextRetryAt,
		}
		// Every event here but the original is a resend of it.
		if d.WebhookEventID != rootID {
			view.IsReplay = true
			view.ReplayEventID = d.WebhookEventID
		}
		out = append(out, view)
	}

	respond.JSON(w, http.StatusOK, DeliveriesResponse{
		RootEventID: rootID,
		Deliveries:  out,
	})
}
