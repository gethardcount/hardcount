package webhook

import (
	"context"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

type Store interface {
	// Endpoints
	CreateEndpoint(ctx context.Context, tenantID string, ep domain.WebhookEndpoint) (domain.WebhookEndpoint, error)
	GetEndpoint(ctx context.Context, tenantID, id string) (domain.WebhookEndpoint, error)
	// UpdateEndpoint changes the URL, description, events and active flag. The
	// signing secret stays the same.
	UpdateEndpoint(ctx context.Context, tenantID string, ep domain.WebhookEndpoint) (domain.WebhookEndpoint, error)
	ListEndpoints(ctx context.Context, tenantID string) ([]domain.WebhookEndpoint, error)
	DeleteEndpoint(ctx context.Context, tenantID, id string) error
	// RotateEndpointSecret makes newSecret the endpoint's signing secret. The
	// old one stays valid beside it for gracePeriod, or ends at once when that
	// is zero.
	RotateEndpointSecret(ctx context.Context, tenantID, id, newSecret string, gracePeriod time.Duration) (domain.WebhookEndpoint, error)

	// Events
	CreateEvent(ctx context.Context, tenantID string, event domain.WebhookEvent) (domain.WebhookEvent, error)
	// CreateEventWithDeliveries saves the event and a delivery for each
	// endpoint in one transaction. Each delivery is leased for birthLease to
	// the caller, which makes the first attempt. outboxRowID, when set, is the
	// outbox row the event comes from, and is marked dispatched in the same
	// transaction. When that row is not pending, nothing is written and it
	// returns ErrOutboxRowNotPending.
	CreateEventWithDeliveries(ctx context.Context, tenantID string, event domain.WebhookEvent, endpointIDs []string, birthLease time.Duration, outboxRowID string) (domain.WebhookEvent, []domain.WebhookDelivery, error)
	// CreateDeliveriesForEvent saves a delivery for each endpoint for an event
	// that exists already, such as a replay. They are leased as in
	// CreateEventWithDeliveries.
	CreateDeliveriesForEvent(ctx context.Context, tenantID, eventID string, endpointIDs []string, birthLease time.Duration) ([]domain.WebhookDelivery, error)
	// ListEvents returns one page of the events, newest first, and how many
	// there are.
	ListEvents(ctx context.Context, tenantID string, limit, offset int) ([]domain.WebhookEvent, int, error)
	// EventDeliveryStatuses returns one status for each event: "pending" if
	// any of its deliveries is, else "failed" if any is, else "delivered". An
	// event without deliveries is absent, because no endpoint listened for it.
	EventDeliveryStatuses(ctx context.Context, tenantID string, eventIDs []string) (map[string]string, error)
	GetEvent(ctx context.Context, tenantID, id string) (domain.WebhookEvent, error)
	// CreateReplayEvent copies an event into a new one whose
	// replay_of_event_id names the original. The copy gets deliveries of its
	// own.
	CreateReplayEvent(ctx context.Context, tenantID, originalEventID string) (domain.WebhookEvent, error)

	// Deliveries
	CreateDelivery(ctx context.Context, tenantID string, d domain.WebhookDelivery) (domain.WebhookDelivery, error)
	// UpdateDelivery records the result of an attempt. expectedAttempts is the
	// attempt_count that the caller read. When the delivery has another one by
	// now, or is no longer pending, nothing is written and it returns
	// ErrStaleDeliveryMark. Otherwise two attempts at once could be counted as
	// one.
	UpdateDelivery(ctx context.Context, tenantID string, d domain.WebhookDelivery, expectedAttempts int) (domain.WebhookDelivery, error)
	ListDeliveries(ctx context.Context, tenantID, eventID string) ([]domain.WebhookDelivery, error)
	GetDelivery(ctx context.Context, tenantID, id string) (domain.WebhookDelivery, error)
	// ListDeliveriesByEndpoint returns one page of the deliveries to one
	// endpoint, the newest first, and how many there are. Each has its event's
	// type and the original of a replay.
	ListDeliveriesByEndpoint(ctx context.Context, tenantID, endpointID string, limit, offset int) ([]domain.WebhookDelivery, int, error)

	// Retry support (cross-tenant, system-level)
	ListPendingDeliveries(ctx context.Context, limit int) ([]domain.WebhookDelivery, error)
}
