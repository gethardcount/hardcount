package payment

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stripe/stripe-go/v82/webhook"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenantstripe"
)

const maxWebhookBodySize = 65536 // 64KB

// EndpointResolver finds the tenant and the signing secret of a webhook
// endpoint. *tenantstripe.Service implements it.
type EndpointResolver interface {
	LookupEndpoint(ctx context.Context, endpointID string) (tenantstripe.EndpointLookup, error)
}

type Handler struct {
	stripe    *Stripe
	endpoints EndpointResolver
}

// NewHandler returns the handler of Stripe's webhooks. Each tenant adds
// /v1/webhooks/stripe/{endpoint_id} to their own Stripe account, and the ID in
// it (hc_spc_…) says whose event it is and which secret signed it. No one
// secret works for the whole server.
func NewHandler(stripe *Stripe, endpoints EndpointResolver) *Handler {
	return &Handler{
		stripe:    stripe,
		endpoints: endpoints,
	}
}

func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Post("/stripe/{endpoint_id}", h.handleStripeWebhook)
	return r
}

func (h *Handler) handleStripeWebhook(w http.ResponseWriter, r *http.Request) {
	endpointID := chi.URLParam(r, "endpoint_id")
	if endpointID == "" {
		respond.NotFound(w, r, "webhook_endpoint")
		return
	}

	// Find the endpoint before reading the body, so a made-up URL costs
	// little.
	lookup, err := h.endpoints.LookupEndpoint(r.Context(), endpointID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			// The tenant has disconnected, has saved no webhook secret, or the
			// ID is made up. The answer is the same, so it tells a stranger
			// nothing.
			respond.NotFound(w, r, "webhook_endpoint")
			return
		}
		slog.ErrorContext(r.Context(), "webhook endpoint lookup failed",
			"endpoint_id", endpointID, "error", err)
		respond.InternalError(w, r)
		return
	}

	// Read one byte more than allowed, to notice a body that is too large. Cut
	// off at the limit, it would fail the signature check, and the operator
	// would look for a wrong secret while Stripe gives up on the event.
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBodySize+1))
	if err != nil {
		respond.BadRequest(w, r, "failed to read body")
		return
	}
	if len(body) > maxWebhookBodySize {
		slog.ErrorContext(r.Context(), "stripe webhook body exceeds the size cap — Stripe will retry ~3 days then drop the event permanently; raise maxWebhookBodySize if this event type is legitimate",
			"endpoint_id", endpointID,
			"tenant_id", lookup.TenantID,
			"cap_bytes", maxWebhookBodySize,
		)
		respond.Error(w, r, http.StatusRequestEntityTooLarge, "payload_too_large",
			"webhook body exceeds the size cap")
		return
	}

	// Use Stripe's own check. It refuses a signature more than 5 minutes old,
	// and accepts one from the future: a server clock that runs behind must
	// not refuse every event.
	sigHeader := r.Header.Get("Stripe-Signature")
	if err := webhook.ValidatePayload(body, sigHeader, lookup.WebhookSecret); err != nil {
		slog.WarnContext(r.Context(), "stripe webhook signature verification failed",
			"endpoint_id", endpointID,
			"tenant_id", lookup.TenantID,
			"reason", err.Error(),
		)
		respond.BadRequest(w, r, "invalid signature")
		return
	}

	// Accept only an event that has the object itself in it. A thin event
	// (object "v2.core.event") has not, and refusing it shows the operator
	// failed deliveries in Stripe.
	var head struct {
		ID     string `json:"id"`
		Object string `json:"object"`
	}
	if err := json.Unmarshal(body, &head); err != nil {
		respond.BadRequest(w, r, "invalid JSON")
		return
	}
	if head.Object != "event" {
		slog.WarnContext(r.Context(), "stripe webhook is not a snapshot event: in Stripe, add an event destination with the Snapshot payload style, save its signing secret in Settings → Payments, and delete the thin one",
			"endpoint_id", endpointID,
			"tenant_id", lookup.TenantID,
			"stripe_event_id", head.ID,
			"object", head.Object,
		)
		respond.Error(w, r, http.StatusBadRequest, "snapshot_events_only",
			"This endpoint takes snapshot events. In Stripe, add an event destination with the Snapshot payload style, save its signing secret in Settings → Payments, and delete this one.")
		return
	}

	event, metaTenant, err := parseStripeEvent(body, lookup.TenantID, lookup.Livemode)
	switch {
	case errors.Is(err, errEventUnreadable):
		respond.BadRequest(w, r, "invalid JSON")
		return
	case errors.Is(err, errEventModeMismatch):
		slog.WarnContext(r.Context(), "stripe webhook livemode mismatch",
			"endpoint_id", endpointID,
			"tenant_id", lookup.TenantID,
			"endpoint_mode", domain.ModeName(lookup.Livemode),
			"payload_mode", domain.ModeName(!lookup.Livemode),
			"stripe_event_id", event.StripeEventID,
		)
		respond.BadRequest(w, r, "livemode mismatch")
		return
	case errors.Is(err, errEventOtherTenant):
		slog.WarnContext(r.Context(), "stripe webhook tenant mismatch",
			"endpoint_id", endpointID,
			"endpoint_tenant", lookup.TenantID,
			"metadata_tenant", metaTenant,
			"stripe_event_id", event.StripeEventID,
		)
		respond.BadRequest(w, r, "tenant mismatch")
		return
	case errors.Is(err, errEventNotHardcount):
		// Something of the tenant's own, not Hardcount's: accept it and do
		// nothing.
		respond.JSON(w, http.StatusOK, map[string]string{"status": "skipped", "reason": "no hardcount metadata"})
		return
	}

	// Put the endpoint's tenant and mode on ctx. Row-level security needs them
	// for every write below.
	ctx := auth.WithTenantID(r.Context(), lookup.TenantID)
	ctx = postgres.WithLivemode(ctx, lookup.Livemode)

	if err := h.stripe.HandleWebhook(ctx, lookup.TenantID, event); err != nil {
		slog.ErrorContext(ctx, "webhook processing failed",
			"stripe_event_id", event.StripeEventID,
			"event_type", event.EventType,
			"tenant_id", lookup.TenantID,
			"error", err,
		)
		// Answer 500, so Stripe sends the event again. HandleWebhook returns
		// an error only when trying again can help, and has then not marked
		// the event as seen. Answering 200 would lose it. Do not send Stripe
		// the error's text, which may hold internals.
		respond.InternalError(w, r)
		return
	}

	respond.JSON(w, http.StatusOK, map[string]string{"status": "processed"})
}

// The reasons parseStripeEvent refuses an event body. The webhook handler
// answers each one with its own status. The restore catch-up skips the event.
var (
	errEventUnreadable   = errors.New("invalid JSON")
	errEventModeMismatch = errors.New("livemode mismatch")
	errEventOtherTenant  = errors.New("tenant mismatch")
	errEventNotHardcount = errors.New("no hardcount metadata")
)

// parseStripeEvent reads a Stripe event for the account it came to. The
// webhook and the restore catch-up both use it, so an event goes to the same
// tenant either way, also when several tenants share a Stripe account. It
// returns:
//
//   - errEventUnreadable: the body is not JSON;
//   - errEventModeMismatch: the event is of the other mode, so it was not
//     meant for this account's key or secret;
//   - errEventOtherTenant: hardcount_tenant_id names another tenant, which is
//     returned as metaTenant. The Stripe account sends to the wrong endpoint;
//   - errEventNotHardcount: no hardcount_tenant_id, on a type that needs one
//     (endpointAuthoritativeEvent). The event is about something the tenant
//     made in Stripe themselves, and callers skip it.
//
// StripeEventID is set even with an error, for the log.
func parseStripeEvent(body []byte, tenantID string, livemode bool) (event domain.StripeWebhookEvent, metaTenant string, err error) {
	var raw struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Created  int64  `json:"created"`
		Livemode bool   `json:"livemode"`
		Data     struct {
			Object json.RawMessage `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return domain.StripeWebhookEvent{}, "", errEventUnreadable
	}
	event.StripeEventID = raw.ID
	if raw.Livemode != livemode {
		return event, "", errEventModeMismatch
	}

	var obj struct {
		ID     string `json:"id"`
		Object string `json:"object"`
		// PaymentIntent is read only from a Dispute, whose own id is not a
		// payment's (see below).
		PaymentIntent json.RawMessage `json:"payment_intent"`
		Status        string          `json:"status"`
		Amount        int64           `json:"amount"`
		Currency      string          `json:"currency"`
		Customer      string          `json:"customer"`
		LastError     *struct {
			Message string `json:"message"`
		} `json:"last_payment_error"`
		Metadata map[string]string `json:"metadata"`
	}
	_ = json.Unmarshal(raw.Data.Object, &obj) // an unreadable object has no fields: the guard below skips it, and an authoritative type's handler refuses its empty id

	metaTenant = obj.Metadata["hardcount_tenant_id"]
	if metaTenant != "" && metaTenant != tenantID {
		return event, metaTenant, errEventOtherTenant
	}
	if metaTenant == "" && !endpointAuthoritativeEvent(raw.Type) {
		// The object is the tenant's own. endpointAuthoritativeEvent lists the
		// types let through without the metadata, and why.
		return event, "", errEventNotHardcount
	}

	// Stripe's sentence for a failed payment. It is saved on the event, and
	// handlePaymentFailed copies it to the invoice's last_payment_error.
	failureMsg := ""
	if obj.LastError != nil {
		failureMsg = obj.LastError.Message
	}

	amount := obj.Amount
	// The audit row's payment_intent_id names the payment. For a Dispute the
	// object's own id is the dispute's (du_…), so the disputed PaymentIntent
	// goes there instead.
	paymentIntentID := obj.ID
	if obj.Object == "dispute" {
		paymentIntentID = stripeObjectID(obj.PaymentIntent)
	}
	return domain.StripeWebhookEvent{
		StripeEventID:      raw.ID,
		EventType:          raw.Type,
		ObjectType:         obj.Object,
		PaymentIntentID:    paymentIntentID,
		PaymentStatus:      obj.Status,
		AmountCents:        &amount,
		Currency:           obj.Currency,
		CustomerExternalID: obj.Customer,
		FailureMessage:     failureMsg,
		InvoiceID:          obj.Metadata["hardcount_invoice_id"],
		Payload:            map[string]any{"raw": string(body)},
		OccurredAt:         time.Unix(raw.Created, 0).UTC(),
		Livemode:           livemode,
	}, metaTenant, nil
}

// endpointAuthoritativeEvent reports whether events of this type are accepted
// without hardcount_tenant_id, for the endpoint's tenant. The handler then
// sees from what the event names whether it is about something of Hardcount's.
//
// A payment_intent event always needs the ID, or the tenant's other charges on
// the same Stripe account would be taken in.
func endpointAuthoritativeEvent(eventType string) bool {
	switch eventType {
	case "setup_intent.succeeded", "setup_intent.setup_failed":
		// A SetupIntent made outside Hardcount has no such ID, and can still
		// save a card on a Stripe customer that Hardcount knows. The handler
		// looks for that customer, and does nothing for anyone else.
		// setup_failed is only logged.
		return true
	case "refund.created", "charge.refund.updated", "refund.updated", "refund.failed":
		// A refund never has the ID: it does not take the payment's metadata.
		// Hardcount's own have hardcount_cn_id, and one made in Stripe has
		// nothing. The handler finds the credit note by the refund's ID, or
		// the invoice by the payment (ADR-134), and does nothing when neither
		// is Hardcount's.
		return true
	case "charge.dispute.created", "charge.dispute.updated", "charge.dispute.closed":
		// A dispute never has the ID either. The handler finds the invoice by
		// the disputed payment, and does nothing when it is not Hardcount's.
		return true
	default:
		return false
	}
}
