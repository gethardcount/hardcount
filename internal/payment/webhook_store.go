package payment

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// PostgresWebhookStore keeps the Stripe events Hardcount has received, in
// stripe_webhook_events.
type PostgresWebhookStore struct {
	db *postgres.DB
}

func NewPostgresWebhookStore(db *postgres.DB) *PostgresWebhookStore {
	return &PostgresWebhookStore{db: db}
}

// WasProcessed implements WebhookStore. It looks by the same columns as
// IngestEvent's ON CONFLICT, so it finds just the rows that would stop an
// insert. Two deliveries at once can both pass here. That is safe, because
// handling an event twice changes nothing more.
func (s *PostgresWebhookStore) WasProcessed(ctx context.Context, tenantID, stripeEventID string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return false, err
	}
	defer postgres.Rollback(tx)

	livemode, err := postgres.Livemode(ctx)

	if err != nil {

		return false, err

	}

	var exists bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM stripe_webhook_events
			WHERE tenant_id = $1 AND livemode = $2 AND stripe_event_id = $3
		)
	`, tenantID, livemode, stripeEventID).Scan(&exists); err != nil {
		return false, fmt.Errorf("check webhook event processed: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return exists, nil
}

func (s *PostgresWebhookStore) IngestEvent(ctx context.Context, tenantID string, event domain.StripeWebhookEvent) (domain.StripeWebhookEvent, bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.StripeWebhookEvent{}, false, err
	}
	defer postgres.Rollback(tx)

	id := postgres.NewID("hc_swe")
	now := time.Now().UTC()
	payloadJSON, _ := json.Marshal(event.Payload)
	if event.Payload == nil {
		payloadJSON = []byte("{}")
	}

	var amountCents *int64
	if event.AmountCents != nil {
		amountCents = event.AmountCents
	}

	livemode, err := postgres.Livemode(ctx)

	if err != nil {

		return domain.StripeWebhookEvent{}, false, err

	}

	err = tx.QueryRowContext(ctx, `
		INSERT INTO stripe_webhook_events (id, tenant_id, livemode, stripe_event_id, event_type, object_type,
			invoice_id, customer_external_id, payment_intent_id, payment_status,
			amount_cents, currency, failure_message, payload, received_at, occurred_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
		ON CONFLICT (tenant_id, livemode, stripe_event_id) DO NOTHING
		RETURNING id
	`, id, tenantID, livemode, event.StripeEventID, event.EventType, event.ObjectType,
		postgres.NullableString(event.InvoiceID), postgres.NullableString(event.CustomerExternalID),
		postgres.NullableString(event.PaymentIntentID), postgres.NullableString(event.PaymentStatus),
		amountCents, postgres.NullableString(event.Currency),
		postgres.NullableString(event.FailureMessage), payloadJSON, now, now,
	).Scan(&event.ID)

	if err != nil {
		// No row came back, so the event is there already.
		if err == sql.ErrNoRows {
			event.ID = ""
			if err := tx.Commit(); err != nil {
				return event, false, err
			}
			return event, false, nil
		}
		_ = tx.Rollback()
		return domain.StripeWebhookEvent{}, false, fmt.Errorf("insert webhook event: %w", err)
	}

	event.TenantID = tenantID
	event.ReceivedAt = now
	if err := tx.Commit(); err != nil {
		return domain.StripeWebhookEvent{}, false, err
	}
	return event, true, nil
}
