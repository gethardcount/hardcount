package webhook

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/crypto"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

type PostgresStore struct {
	db  *postgres.DB
	enc *crypto.Encryptor
}

func NewPostgresStore(db *postgres.DB) *PostgresStore {
	return &PostgresStore{db: db, enc: crypto.NewNoop()}
}

// SetEncryptor sets the key that encrypts the signing secrets. Without one
// they are stored as plain text, and whoever reads the database could sign
// events to every tenant's endpoints.
func (s *PostgresStore) SetEncryptor(enc *crypto.Encryptor) {
	if enc == nil {
		enc = crypto.NewNoop()
	}
	s.enc = enc
}

// lastFour returns the last 4 characters of a signing secret, for the
// dashboard. They are stored beside the encrypted secret, so showing them
// needs no decryption.
func lastFour(secret string) string {
	if len(secret) <= 4 {
		return secret
	}
	return secret[len(secret)-4:]
}

func (s *PostgresStore) CreateEndpoint(ctx context.Context, tenantID string, ep domain.WebhookEndpoint) (domain.WebhookEndpoint, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.WebhookEndpoint{}, err
	}
	defer postgres.Rollback(tx)

	created, err := s.createEndpointTx(ctx, tx, tenantID, ep)
	if err != nil {
		return domain.WebhookEndpoint{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.WebhookEndpoint{}, err
	}
	return created, nil
}

func (s *PostgresStore) createEndpointTx(ctx context.Context, tx *sql.Tx, tenantID string, ep domain.WebhookEndpoint) (domain.WebhookEndpoint, error) {
	id := postgres.NewID("hc_whe")
	now := time.Now().UTC()
	eventsJSON, _ := json.Marshal(ep.Events)

	plaintextSecret := ep.Secret
	secretEncrypted, err := s.enc.Encrypt(plaintextSecret)
	if err != nil {
		return domain.WebhookEndpoint{}, fmt.Errorf("encrypt webhook secret: %w", err)
	}
	secretLast4 := lastFour(plaintextSecret)

	// A new endpoint has one secret. The secondary_* columns stay NULL until
	// the first rotation.
	err = tx.QueryRowContext(ctx, `
		INSERT INTO webhook_endpoints (id, tenant_id, url, description, secret_encrypted, secret_last4, events, active, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$9)
		RETURNING id, tenant_id, livemode, url, COALESCE(description,''), events, active, created_at, updated_at
	`, id, tenantID, ep.URL, postgres.NullableString(ep.Description), secretEncrypted, secretLast4, eventsJSON, ep.Active, now,
	).Scan(&ep.ID, &ep.TenantID, &ep.Livemode, &ep.URL, &ep.Description, &eventsJSON, &ep.Active, &ep.CreatedAt, &ep.UpdatedAt)
	if err != nil {
		return domain.WebhookEndpoint{}, err
	}
	_ = json.Unmarshal(eventsJSON, &ep.Events)
	ep.Secret = plaintextSecret // Callers need it once to show to the user.
	ep.SecretLast4 = secretLast4
	return ep, nil
}

func (s *PostgresStore) GetEndpoint(ctx context.Context, tenantID, id string) (domain.WebhookEndpoint, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.WebhookEndpoint{}, err
	}
	defer postgres.Rollback(tx)

	var ep domain.WebhookEndpoint
	var eventsJSON []byte
	var secretEncrypted string
	var secondaryEncrypted sql.NullString
	var secondaryLast4 sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT id, tenant_id, livemode, url, COALESCE(description,''), secret_encrypted, secret_last4,
			secondary_secret_encrypted, secondary_secret_last4, secondary_secret_expires_at,
			events, active, created_at, updated_at
		FROM webhook_endpoints WHERE id = $1 AND deleted_at IS NULL
	`, id).Scan(&ep.ID, &ep.TenantID, &ep.Livemode, &ep.URL, &ep.Description,
		&secretEncrypted, &ep.SecretLast4,
		&secondaryEncrypted, &secondaryLast4, &ep.SecondarySecretExpiresAt,
		&eventsJSON, &ep.Active, &ep.CreatedAt, &ep.UpdatedAt)
	if err == sql.ErrNoRows {
		return domain.WebhookEndpoint{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.WebhookEndpoint{}, err
	}
	if ep.Secret, err = s.enc.Decrypt(secretEncrypted); err != nil {
		return domain.WebhookEndpoint{}, fmt.Errorf("decrypt webhook secret: %w", err)
	}
	if secondaryEncrypted.Valid && secondaryEncrypted.String != "" {
		if ep.SecondarySecret, err = s.enc.Decrypt(secondaryEncrypted.String); err != nil {
			return domain.WebhookEndpoint{}, fmt.Errorf("decrypt secondary webhook secret: %w", err)
		}
	}
	if secondaryLast4.Valid {
		ep.SecondarySecretLast4 = secondaryLast4.String
	}
	_ = json.Unmarshal(eventsJSON, &ep.Events)
	return ep, nil
}

// UpdateEndpoint implements Store. The caller has checked the URL and the
// event names.
func (s *PostgresStore) UpdateEndpoint(ctx context.Context, tenantID string, ep domain.WebhookEndpoint) (domain.WebhookEndpoint, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.WebhookEndpoint{}, err
	}
	defer postgres.Rollback(tx)

	eventsJSON, err := json.Marshal(ep.Events)
	if err != nil {
		return domain.WebhookEndpoint{}, fmt.Errorf("marshal events: %w", err)
	}
	var out domain.WebhookEndpoint
	var outEvents []byte
	var secondaryLast4 sql.NullString
	err = tx.QueryRowContext(ctx, `
		UPDATE webhook_endpoints SET
			url = $1, description = $2, events = $3, active = $4, updated_at = NOW()
		WHERE id = $5
		RETURNING id, tenant_id, livemode, url, COALESCE(description,''), secret_last4,
			secondary_secret_last4, secondary_secret_expires_at,
			events, active, created_at, updated_at
	`, ep.URL, ep.Description, eventsJSON, ep.Active, ep.ID).
		Scan(&out.ID, &out.TenantID, &out.Livemode, &out.URL, &out.Description, &out.SecretLast4,
			&secondaryLast4, &out.SecondarySecretExpiresAt,
			&outEvents, &out.Active, &out.CreatedAt, &out.UpdatedAt)
	if err == sql.ErrNoRows {
		return domain.WebhookEndpoint{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.WebhookEndpoint{}, err
	}
	_ = json.Unmarshal(outEvents, &out.Events)
	if secondaryLast4.Valid {
		out.SecondarySecretLast4 = secondaryLast4.String
	}
	if err := tx.Commit(); err != nil {
		return domain.WebhookEndpoint{}, err
	}
	return out, nil
}

func (s *PostgresStore) ListEndpoints(ctx context.Context, tenantID string) ([]domain.WebhookEndpoint, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	// Return inactive endpoints too, so that the dashboard can show, change
	// and delete them. Whoever sends an event skips them.
	rows, err := tx.QueryContext(ctx, `
		SELECT id, tenant_id, livemode, url, COALESCE(description,''), secret_encrypted, secret_last4,
			secondary_secret_encrypted, secondary_secret_last4, secondary_secret_expires_at,
			events, active, created_at, updated_at
		FROM webhook_endpoints WHERE deleted_at IS NULL ORDER BY created_at DESC, id DESC
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var endpoints []domain.WebhookEndpoint
	for rows.Next() {
		var ep domain.WebhookEndpoint
		var eventsJSON []byte
		var secretEncrypted string
		var secondaryEncrypted sql.NullString
		var secondaryLast4 sql.NullString
		if err := rows.Scan(&ep.ID, &ep.TenantID, &ep.Livemode, &ep.URL, &ep.Description,
			&secretEncrypted, &ep.SecretLast4,
			&secondaryEncrypted, &secondaryLast4, &ep.SecondarySecretExpiresAt,
			&eventsJSON, &ep.Active, &ep.CreatedAt, &ep.UpdatedAt); err != nil {
			return nil, err
		}
		if ep.Secret, err = s.enc.Decrypt(secretEncrypted); err != nil {
			return nil, fmt.Errorf("decrypt webhook secret: %w", err)
		}
		if secondaryEncrypted.Valid && secondaryEncrypted.String != "" {
			if ep.SecondarySecret, err = s.enc.Decrypt(secondaryEncrypted.String); err != nil {
				return nil, fmt.Errorf("decrypt secondary webhook secret: %w", err)
			}
		}
		if secondaryLast4.Valid {
			ep.SecondarySecretLast4 = secondaryLast4.String
		}
		_ = json.Unmarshal(eventsJSON, &ep.Events)
		endpoints = append(endpoints, ep)
	}
	return endpoints, rows.Err()
}

func (s *PostgresStore) DeleteEndpoint(ctx context.Context, tenantID, id string) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	// A deleted endpoint is in no list any more. A paused one is only active =
	// false: it is still shown, and can be resumed.
	result, err := tx.ExecContext(ctx, `UPDATE webhook_endpoints SET active = false, deleted_at = now(), updated_at = now() WHERE id = $1 AND deleted_at IS NULL`, id)
	if err != nil {
		return err
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return errs.ErrNotFound
	}
	return tx.Commit()
}

func (s *PostgresStore) RotateEndpointSecret(ctx context.Context, tenantID, id, newSecret string, gracePeriod time.Duration) (domain.WebhookEndpoint, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.WebhookEndpoint{}, err
	}
	defer postgres.Rollback(tx)

	// Lock the row, so that two rotations at once cannot both keep the same
	// old secret and lose the one between them. The lock also keeps a delete
	// out until the commit, so the UPDATE below need not check deleted_at.
	var currentEncrypted, currentLast4 string
	err = tx.QueryRowContext(ctx, `
		SELECT secret_encrypted, secret_last4
		FROM webhook_endpoints WHERE id = $1 AND deleted_at IS NULL FOR UPDATE
	`, id).Scan(&currentEncrypted, &currentLast4)
	if err == sql.ErrNoRows {
		return domain.WebhookEndpoint{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.WebhookEndpoint{}, err
	}

	newEncrypted, err := s.enc.Encrypt(newSecret)
	if err != nil {
		return domain.WebhookEndpoint{}, fmt.Errorf("encrypt webhook secret: %w", err)
	}
	newLast4 := lastFour(newSecret)

	var (
		secondaryEncArg  any
		secondaryLastArg any
		secondaryExpArg  any
		expiresAt        *time.Time
	)
	if gracePeriod > 0 {
		secondaryEncArg = currentEncrypted
		secondaryLastArg = currentLast4
		exp := time.Now().UTC().Add(gracePeriod)
		expiresAt = &exp
		secondaryExpArg = exp
	}

	var ep domain.WebhookEndpoint
	var eventsJSON []byte
	var secondaryLast4Scan sql.NullString
	err = tx.QueryRowContext(ctx, `
		UPDATE webhook_endpoints SET
			secret_encrypted = $1,
			secret_last4 = $2,
			secondary_secret_encrypted = $3,
			secondary_secret_last4 = $4,
			secondary_secret_expires_at = $5,
			updated_at = NOW()
		WHERE id = $6
		RETURNING id, tenant_id, livemode, url, COALESCE(description,''),
			secondary_secret_last4, secondary_secret_expires_at,
			events, active, created_at, updated_at
	`, newEncrypted, newLast4, secondaryEncArg, secondaryLastArg, secondaryExpArg, id).
		Scan(&ep.ID, &ep.TenantID, &ep.Livemode, &ep.URL, &ep.Description,
			&secondaryLast4Scan, &ep.SecondarySecretExpiresAt,
			&eventsJSON, &ep.Active, &ep.CreatedAt, &ep.UpdatedAt)
	if err != nil {
		return domain.WebhookEndpoint{}, err
	}
	_ = json.Unmarshal(eventsJSON, &ep.Events)
	ep.Secret = newSecret
	ep.SecretLast4 = newLast4
	if secondaryLast4Scan.Valid {
		ep.SecondarySecretLast4 = secondaryLast4Scan.String
	}
	// Return the expiry that was written.
	if ep.SecondarySecretExpiresAt == nil && expiresAt != nil {
		ep.SecondarySecretExpiresAt = expiresAt
	}
	if err := tx.Commit(); err != nil {
		return domain.WebhookEndpoint{}, err
	}
	return ep, nil
}

func (s *PostgresStore) CreateEvent(ctx context.Context, tenantID string, event domain.WebhookEvent) (domain.WebhookEvent, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.WebhookEvent{}, err
	}
	defer postgres.Rollback(tx)

	id := postgres.NewID("hc_whevt")
	now := time.Now().UTC()
	payloadJSON, _ := json.Marshal(event.Payload)

	event.ID = id
	event.TenantID = tenantID
	event.CreatedAt = now

	// The database sets livemode from the transaction's mode, so read it back.
	// replay_of_event_id is NULL here; only CreateReplayEvent sets it.
	err = tx.QueryRowContext(ctx, `
		INSERT INTO webhook_events (id, tenant_id, event_type, payload, created_at, replay_of_event_id)
		VALUES ($1,$2,$3,$4,$5,$6)
		RETURNING livemode
	`, id, tenantID, event.EventType, payloadJSON, now, postgres.NullableStringPtr(event.ReplayOfEventID)).Scan(&event.Livemode)
	if err != nil {
		return domain.WebhookEvent{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.WebhookEvent{}, err
	}
	return event, nil
}

// CreateEventWithDeliveries implements Store. Were the event saved alone, a
// crash before its deliveries would leave an event that nobody gets.
//
// Each delivery starts with a lease (next_retry_at = now + birthLease). The
// process that saved it makes the first attempt during the lease. If it
// crashes, the retry worker takes the delivery when the lease ends. The two
// never send it at once.
//
// The outbox row is marked in the same transaction for a similar reason. If a
// crash came between the two, the row would be dispatched again as a second
// event, with a new ID, and endpoints could not tell that it is the same. A
// row that is not pending was dispatched by another claim, or given up.
func (s *PostgresStore) CreateEventWithDeliveries(ctx context.Context, tenantID string, event domain.WebhookEvent, endpointIDs []string, birthLease time.Duration, outboxRowID string) (domain.WebhookEvent, []domain.WebhookDelivery, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.WebhookEvent{}, nil, err
	}
	defer postgres.Rollback(tx)

	id := postgres.NewID("hc_whevt")
	now := time.Now().UTC()
	payloadJSON, _ := json.Marshal(event.Payload)

	event.ID = id
	event.TenantID = tenantID
	event.CreatedAt = now

	err = tx.QueryRowContext(ctx, `
		INSERT INTO webhook_events (id, tenant_id, event_type, payload, created_at, replay_of_event_id)
		VALUES ($1,$2,$3,$4,$5,$6)
		RETURNING livemode
	`, id, tenantID, event.EventType, payloadJSON, now, postgres.NullableStringPtr(event.ReplayOfEventID)).Scan(&event.Livemode)
	if err != nil {
		return domain.WebhookEvent{}, nil, err
	}

	deliveries := make([]domain.WebhookDelivery, 0, len(endpointIDs))
	lease := now.Add(birthLease)
	for _, epID := range endpointIDs {
		d := domain.WebhookDelivery{
			ID:                postgres.NewID("hc_whd"),
			TenantID:          tenantID,
			WebhookEndpointID: epID,
			WebhookEventID:    id,
			Status:            domain.DeliveryPending,
			NextRetryAt:       &lease,
			CreatedAt:         now,
		}
		if err := tx.QueryRowContext(ctx, `
			INSERT INTO webhook_deliveries (id, tenant_id, webhook_endpoint_id, webhook_event_id,
				status, next_retry_at, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7)
			RETURNING livemode
		`, d.ID, tenantID, epID, id, d.Status, lease, now).Scan(&d.Livemode); err != nil {
			return domain.WebhookEvent{}, nil, fmt.Errorf("create delivery for endpoint %s: %w", epID, err)
		}
		deliveries = append(deliveries, d)
	}

	if outboxRowID != "" {
		// One outbox row must make one event. The UPDATE locks the row, so a
		// second transaction waits for the first and then finds the row
		// dispatched. Returning here rolls back this event and its deliveries.
		res, err := tx.ExecContext(ctx, `
			UPDATE webhook_outbox
			SET status = 'dispatched', dispatched_at = now(), last_error = NULL
			WHERE id = $1 AND status = 'pending'
		`, outboxRowID)
		if err != nil {
			return domain.WebhookEvent{}, nil, fmt.Errorf("mark outbox row %s: %w", outboxRowID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return domain.WebhookEvent{}, nil, fmt.Errorf("mark outbox row %s: %w", outboxRowID, err)
		}
		if n == 0 {
			return domain.WebhookEvent{}, nil, ErrOutboxRowNotPending
		}
	}

	if err := tx.Commit(); err != nil {
		return domain.WebhookEvent{}, nil, err
	}
	return event, deliveries, nil
}

// CreateDeliveriesForEvent implements Store. It saves all of them in one
// transaction. Otherwise some endpoints could get the replay with no record
// that others did not.
func (s *PostgresStore) CreateDeliveriesForEvent(ctx context.Context, tenantID, eventID string, endpointIDs []string, birthLease time.Duration) ([]domain.WebhookDelivery, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	now := time.Now().UTC()
	lease := now.Add(birthLease)
	out := make([]domain.WebhookDelivery, 0, len(endpointIDs))
	for _, epID := range endpointIDs {
		d := domain.WebhookDelivery{
			ID:                postgres.NewID("hc_whd"),
			TenantID:          tenantID,
			WebhookEndpointID: epID,
			WebhookEventID:    eventID,
			Status:            domain.DeliveryPending,
			NextRetryAt:       &lease,
			CreatedAt:         now,
		}
		if err := tx.QueryRowContext(ctx, `
			INSERT INTO webhook_deliveries (id, tenant_id, webhook_endpoint_id, webhook_event_id,
				status, next_retry_at, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7)
			RETURNING livemode
		`, d.ID, tenantID, epID, eventID, d.Status, lease, now).Scan(&d.Livemode); err != nil {
			return nil, fmt.Errorf("create delivery for endpoint %s: %w", epID, err)
		}
		out = append(out, d)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// CreateReplayEvent implements Store. The copy has the original's type and
// payload.
func (s *PostgresStore) CreateReplayEvent(ctx context.Context, tenantID, originalEventID string) (domain.WebhookEvent, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.WebhookEvent{}, err
	}
	defer postgres.Rollback(tx)

	// Row-level security hides another tenant's event.
	var (
		eventType     string
		payloadJSON   []byte
		origReplay    sql.NullString
		rootCreatedAt time.Time
	)
	// Without a replay_of_event_id the event is itself the original, and
	// root.created_at is NULL. rootID below follows the same rule.
	err = tx.QueryRowContext(ctx, `
		SELECT o.event_type, o.payload, o.replay_of_event_id, COALESCE(root.created_at, o.created_at)
		FROM webhook_events o
		LEFT JOIN webhook_events root ON root.id = o.replay_of_event_id
		WHERE o.id = $1
	`, originalEventID).Scan(&eventType, &payloadJSON, &origReplay, &rootCreatedAt)
	if err == sql.ErrNoRows {
		return domain.WebhookEvent{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.WebhookEvent{}, err
	}

	// A replay of a replay names the original too, never the replay between.
	// The deliveries of all of them are then found with one condition.
	rootID := originalEventID
	if origReplay.Valid && origReplay.String != "" {
		rootID = origReplay.String
	}

	id := postgres.NewID("hc_whevt")
	now := time.Now().UTC()
	clone := domain.WebhookEvent{
		ID:                id,
		TenantID:          tenantID,
		EventType:         eventType,
		ReplayOfEventID:   &rootID,
		ReplayOfCreatedAt: rootCreatedAt,
		CreatedAt:         now,
	}
	_ = json.Unmarshal(payloadJSON, &clone.Payload)

	err = tx.QueryRowContext(ctx, `
		INSERT INTO webhook_events (id, tenant_id, event_type, payload, created_at, replay_of_event_id)
		VALUES ($1,$2,$3,$4,$5,$6)
		RETURNING livemode
	`, id, tenantID, eventType, payloadJSON, now, rootID).Scan(&clone.Livemode)
	if err != nil {
		return domain.WebhookEvent{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.WebhookEvent{}, err
	}
	return clone, nil
}

// GetEvent returns one event of the tenant.
func (s *PostgresStore) GetEvent(ctx context.Context, tenantID, id string) (domain.WebhookEvent, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.WebhookEvent{}, err
	}
	defer postgres.Rollback(tx)

	var e domain.WebhookEvent
	var payloadJSON []byte
	var replayOf sql.NullString
	var rootCreatedAt sql.NullTime
	err = tx.QueryRowContext(ctx, `
		SELECT e.id, e.tenant_id, e.livemode, e.event_type, e.payload, e.created_at, e.replay_of_event_id, root.created_at
		FROM webhook_events e
		LEFT JOIN webhook_events root ON root.id = e.replay_of_event_id
		WHERE e.id = $1
	`, id).Scan(&e.ID, &e.TenantID, &e.Livemode, &e.EventType, &payloadJSON, &e.CreatedAt, &replayOf, &rootCreatedAt)
	if err == sql.ErrNoRows {
		return domain.WebhookEvent{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.WebhookEvent{}, err
	}
	_ = json.Unmarshal(payloadJSON, &e.Payload)
	if replayOf.Valid {
		s := replayOf.String
		e.ReplayOfEventID = &s
		e.ReplayOfCreatedAt = rootCreatedAt.Time
	}
	return e, nil
}

// EventDeliveryStatuses implements Store.
func (s *PostgresStore) EventDeliveryStatuses(ctx context.Context, tenantID string, eventIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(eventIDs))
	if len(eventIDs) == 0 {
		return out, nil
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	// The IDs go in as one string, because the driver does not take a
	// []string. IDs have no commas. Name the tenant too, or Postgres does not
	// use the index: the OR in the security policy prevents it.
	rows, err := tx.QueryContext(ctx, `
		SELECT webhook_event_id,
			CASE
				WHEN COUNT(*) FILTER (WHERE status = 'pending') > 0 THEN 'pending'
				WHEN COUNT(*) FILTER (WHERE status = 'failed')  > 0 THEN 'failed'
				ELSE 'delivered'
			END
		FROM webhook_deliveries
		WHERE tenant_id = $1 AND webhook_event_id = ANY(string_to_array($2, ','))
		GROUP BY webhook_event_id
	`, tenantID, strings.Join(eventIDs, ","))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			return nil, err
		}
		out[id] = status
	}
	return out, rows.Err()
}

// ListEvents returns one page of the tenant's webhook events, newest first,
// and how many events there are.
func (s *PostgresStore) ListEvents(ctx context.Context, tenantID string, limit, offset int) ([]domain.WebhookEvent, int, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, 0, err
	}
	defer postgres.Rollback(tx)

	// 50 rows unless the caller says otherwise, and 100 at most.
	if limit <= 0 {
		limit = 50
	} else if limit > 100 {
		limit = 100
	}

	var total int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM webhook_events`).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, tenant_id, livemode, event_type, payload, created_at, replay_of_event_id
		FROM webhook_events ORDER BY created_at DESC, id DESC LIMIT $1 OFFSET $2
	`, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	var events []domain.WebhookEvent
	for rows.Next() {
		var e domain.WebhookEvent
		var payloadJSON []byte
		var replayOf sql.NullString
		if err := rows.Scan(&e.ID, &e.TenantID, &e.Livemode, &e.EventType, &payloadJSON, &e.CreatedAt, &replayOf); err != nil {
			return nil, 0, err
		}
		_ = json.Unmarshal(payloadJSON, &e.Payload)
		if replayOf.Valid {
			s := replayOf.String
			e.ReplayOfEventID = &s
		}
		events = append(events, e)
	}
	return events, total, rows.Err()
}

func (s *PostgresStore) CreateDelivery(ctx context.Context, tenantID string, d domain.WebhookDelivery) (domain.WebhookDelivery, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.WebhookDelivery{}, err
	}
	defer postgres.Rollback(tx)

	id := postgres.NewID("hc_whd")
	now := time.Now().UTC()

	d.ID = id
	d.TenantID = tenantID
	d.CreatedAt = now

	err = tx.QueryRowContext(ctx, `
		INSERT INTO webhook_deliveries (id, tenant_id, webhook_endpoint_id, webhook_event_id,
			status, created_at)
		VALUES ($1,$2,$3,$4,$5,$6)
		RETURNING livemode
	`, id, tenantID, d.WebhookEndpointID, d.WebhookEventID, d.Status, now).Scan(&d.Livemode)
	if err != nil {
		return domain.WebhookDelivery{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.WebhookDelivery{}, err
	}
	return d, nil
}

func (s *PostgresStore) UpdateDelivery(ctx context.Context, tenantID string, d domain.WebhookDelivery, expectedAttempts int) (domain.WebhookDelivery, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.WebhookDelivery{}, err
	}
	defer postgres.Rollback(tx)

	// Write only when the delivery is still as the attempt found it. After its
	// lease has run out, another worker may have finished the delivery. A late
	// result would then make it pending again, and it would be sent once more.
	res, err := tx.ExecContext(ctx, `
		UPDATE webhook_deliveries SET status=$1, http_status_code=$2,
			response_body=$3, error_message=$4, attempt_count=$5, completed_at=$6,
			next_retry_at=$7
		WHERE id=$8 AND status='pending' AND attempt_count=$9`,
		d.Status, d.HTTPStatusCode, postgres.NullableString(d.ResponseBody),
		postgres.NullableString(d.ErrorMessage), d.AttemptCount, postgres.NullableTime(d.CompletedAt),
		postgres.NullableTime(d.NextRetryAt), d.ID, expectedAttempts)
	if err != nil {
		return domain.WebhookDelivery{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return domain.WebhookDelivery{}, ErrStaleDeliveryMark
	}
	if err := tx.Commit(); err != nil {
		return domain.WebhookDelivery{}, err
	}
	return d, nil
}

// ErrStaleDeliveryMark means that an attempt's result was not recorded,
// because another worker has finished the delivery or counted an attempt
// since. The caller drops its result.
var ErrStaleDeliveryMark = errors.New("webhook: stale delivery mark (row no longer pending)")

// ErrOutboxRowNotPending means that CreateEventWithDeliveries wrote nothing,
// because its outbox row is not pending: another claim has saved the row's
// event, or the row was given up.
var ErrOutboxRowNotPending = errors.New("webhook outbox: the dispatched mark matched no pending row; no event written")

// ListPendingDeliveries claims up to limit deliveries that are due, and
// returns them. It moves their next_retry_at past the end of a lease
// (retryClaimLease), so no other worker takes them while this one sends them.
// If this one crashes, they are claimed again when the lease ends. The lease
// must be longer than sending the whole batch can take, or a delivery could be
// sent twice.
//
// SKIP LOCKED keeps two workers that claim at once from taking the same
// delivery.

func (s *PostgresStore) ListPendingDeliveries(ctx context.Context, limit int) ([]domain.WebhookDelivery, error) {
	if limit <= 0 {
		limit = 10
	}

	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	// The WITH runs the SELECT once; a repeat would take more than limit
	// (see claimBatch in internal/email/outbox.go).
	rows, err := tx.QueryContext(ctx, `
		WITH due AS MATERIALIZED (
			SELECT id FROM webhook_deliveries
			-- next_retry_at IS NULL covers a freshly-created 'pending' row whose
			-- first-attempt goroutine died before writing an outcome (NULL <= NOW()
			-- is never true, so it would otherwise strand forever). Sibling pattern:
			-- the invoice tax-commit list (ListPendingTaxCommit).
			WHERE status = 'pending' AND (next_retry_at IS NULL OR next_retry_at <= NOW())
			ORDER BY next_retry_at ASC NULLS FIRST
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		UPDATE webhook_deliveries
		SET next_retry_at = NOW() + make_interval(secs => $1)
		WHERE id IN (SELECT id FROM due)
		RETURNING id, tenant_id, livemode, webhook_endpoint_id, webhook_event_id, status,
			COALESCE(http_status_code, 0), COALESCE(response_body,''), COALESCE(error_message,''),
			attempt_count, next_retry_at, created_at, completed_at
	`, int(retryClaimLease(limit).Seconds()), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var deliveries []domain.WebhookDelivery
	for rows.Next() {
		var d domain.WebhookDelivery
		if err := rows.Scan(&d.ID, &d.TenantID, &d.Livemode, &d.WebhookEndpointID, &d.WebhookEventID,
			&d.Status, &d.HTTPStatusCode, &d.ResponseBody, &d.ErrorMessage,
			&d.AttemptCount, &d.NextRetryAt, &d.CreatedAt, &d.CompletedAt); err != nil {
			return nil, err
		}
		deliveries = append(deliveries, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return deliveries, tx.Commit()
}

func (s *PostgresStore) ListDeliveries(ctx context.Context, tenantID, eventID string) ([]domain.WebhookDelivery, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	// Read the deliveries of the original and of every replay in one query, in
	// one order of time.
	//
	// Join the endpoint also when it was deleted or paused, because the
	// history must still name it. With the LEFT JOIN a delivery is shown even
	// without its endpoint.
	rows, err := tx.QueryContext(ctx, `
		SELECT d.id, d.tenant_id, d.livemode, d.webhook_endpoint_id, d.webhook_event_id, d.status,
			COALESCE(d.http_status_code, 0), COALESCE(d.response_body,''), COALESCE(d.error_message,''),
			d.attempt_count, d.next_retry_at, d.created_at, d.completed_at,
			COALESCE(ep.url,''), COALESCE(ep.description,'')
		FROM webhook_deliveries d
		JOIN webhook_events e ON e.id = d.webhook_event_id
		LEFT JOIN webhook_endpoints ep ON ep.id = d.webhook_endpoint_id
		WHERE e.id = $1 OR e.replay_of_event_id = $1
		ORDER BY d.created_at ASC
	`, eventID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var deliveries []domain.WebhookDelivery
	for rows.Next() {
		var d domain.WebhookDelivery
		if err := rows.Scan(&d.ID, &d.TenantID, &d.Livemode, &d.WebhookEndpointID, &d.WebhookEventID,
			&d.Status, &d.HTTPStatusCode, &d.ResponseBody, &d.ErrorMessage,
			&d.AttemptCount, &d.NextRetryAt, &d.CreatedAt, &d.CompletedAt,
			&d.EndpointURL, &d.EndpointDescription); err != nil {
			return nil, err
		}
		deliveries = append(deliveries, d)
	}
	return deliveries, rows.Err()
}

func (s *PostgresStore) GetDelivery(ctx context.Context, tenantID, id string) (domain.WebhookDelivery, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.WebhookDelivery{}, err
	}
	defer postgres.Rollback(tx)

	var d domain.WebhookDelivery
	err = tx.QueryRowContext(ctx, `
		SELECT id, tenant_id, livemode, webhook_endpoint_id, webhook_event_id, status,
			COALESCE(http_status_code, 0), COALESCE(response_body,''), COALESCE(error_message,''),
			attempt_count, next_retry_at, created_at, completed_at
		FROM webhook_deliveries WHERE id = $1
	`, id).Scan(&d.ID, &d.TenantID, &d.Livemode, &d.WebhookEndpointID, &d.WebhookEventID,
		&d.Status, &d.HTTPStatusCode, &d.ResponseBody, &d.ErrorMessage,
		&d.AttemptCount, &d.NextRetryAt, &d.CreatedAt, &d.CompletedAt)
	if err == sql.ErrNoRows {
		return domain.WebhookDelivery{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.WebhookDelivery{}, err
	}
	return d, nil
}

// ListDeliveriesByEndpoint implements Store. A delivery always has its event,
// so the inner join drops none.
func (s *PostgresStore) ListDeliveriesByEndpoint(ctx context.Context, tenantID, endpointID string, limit, offset int) ([]domain.WebhookDelivery, int, error) {
	if limit <= 0 {
		limit = 50
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, 0, err
	}
	defer postgres.Rollback(tx)

	var total int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM webhook_deliveries WHERE webhook_endpoint_id = $1`, endpointID).Scan(&total); err != nil {
		return nil, 0, err
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT d.id, d.tenant_id, d.livemode, d.webhook_endpoint_id, d.webhook_event_id, d.status,
			COALESCE(d.http_status_code, 0), COALESCE(d.response_body,''), COALESCE(d.error_message,''),
			d.attempt_count, d.next_retry_at, d.created_at, d.completed_at,
			e.event_type, COALESCE(e.replay_of_event_id,'')
		FROM webhook_deliveries d
		JOIN webhook_events e ON e.id = d.webhook_event_id
		WHERE d.webhook_endpoint_id = $1
		ORDER BY d.created_at DESC, d.id DESC
		LIMIT $2 OFFSET $3
	`, endpointID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	var deliveries []domain.WebhookDelivery
	for rows.Next() {
		var d domain.WebhookDelivery
		if err := rows.Scan(&d.ID, &d.TenantID, &d.Livemode, &d.WebhookEndpointID, &d.WebhookEventID,
			&d.Status, &d.HTTPStatusCode, &d.ResponseBody, &d.ErrorMessage,
			&d.AttemptCount, &d.NextRetryAt, &d.CreatedAt, &d.CompletedAt,
			&d.EventType, &d.EventReplayOfID); err != nil {
			return nil, 0, err
		}
		deliveries = append(deliveries, d)
	}
	return deliveries, total, rows.Err()
}
