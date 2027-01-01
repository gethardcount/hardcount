package paymentmethods

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// Store keeps saved cards. *PostgresStore implements it.
type Store interface {
	List(ctx context.Context, tenantID, customerID string) ([]PaymentMethod, error)
	Get(ctx context.Context, tenantID, paymentMethodID string) (PaymentMethod, error)

	// Upsert saves a card, by its Stripe ID. Saving it again is safe, because
	// Stripe can send a webhook more than once.
	//
	// A card that can be charged becomes the default when:
	//   - makeDefault is set (ADR-021);
	//   - the customer has no default;
	//   - the bank refused the current default for good (ADR-126).
	//
	// replacedDefault is true when it took the place of another card. A card
	// that was removed before stays removed, and is returned as it is.
	//
	// eventType is the payment_method.* event to queue in the same
	// transaction, "" for none, with the card and extra as its data. It is
	// queued only when something the API shows of the card changed.
	Upsert(ctx context.Context, tenantID string, pm PaymentMethod, makeDefault bool, eventType string, extra map[string]any) (out PaymentMethod, replacedDefault bool, err error)

	// SetDefault makes this card the customer's default, in place of any
	// other. It returns ErrNotFound when the card is removed or another
	// customer's, and ErrInvalidState when Hardcount cannot charge it.
	SetDefault(ctx context.Context, tenantID, customerID, paymentMethodID string) (PaymentMethod, error)

	// DetachAndRebalance removes the card. If it was the default, the newest
	// card that can be charged becomes the default in the same transaction,
	// and is returned too. That second result is nil when the default did not
	// move or no such card is left. Removing a card again changes nothing.
	DetachAndRebalance(ctx context.Context, tenantID, customerID, paymentMethodID string) (PaymentMethod, *PaymentMethod, error)

	// CustomersWithDefault reports which of these customers have a default
	// card, in one read. Those without one are not in the map.
	CustomersWithDefault(ctx context.Context, tenantID string, customerIDs []string) (map[string]bool, error)
}

type PostgresStore struct {
	db     *postgres.DB
	outbox OutboxEnqueuer
}

func NewPostgresStore(db *postgres.DB) *PostgresStore { return &PostgresStore{db: db} }

// OutboxEnqueuer queues a webhook event on tx, so the event is sent only if
// the change is saved (ADR-040). *webhook.OutboxStore implements it.
type OutboxEnqueuer interface {
	Enqueue(ctx context.Context, tx *sql.Tx, tenantID, eventType string, payload map[string]any) (string, error)
}

// SetOutboxEnqueuer sets what queues payment_method.attached and .updated
// (Upsert). With none, as in unit tests, no event is queued; wired.Must stops
// the server from starting that way.
func (s *PostgresStore) SetOutboxEnqueuer(o OutboxEnqueuer) { s.outbox = o }

const pmSelectCols = `id, tenant_id, livemode, customer_id, stripe_payment_method_id,
	type, COALESCE(card_brand,''), COALESCE(card_last4,''),
	COALESCE(card_exp_month,0), COALESCE(card_exp_year,0),
	COALESCE(card_fingerprint,''),
	is_default, detached_at, created_at, updated_at`

func scanPM(row interface {
	Scan(dest ...any) error
}, pm *PaymentMethod) error {
	return row.Scan(&pm.ID, &pm.TenantID, &pm.Livemode, &pm.CustomerID, &pm.StripePaymentMethodID,
		&pm.Type, &pm.CardBrand, &pm.CardLast4, &pm.CardExpMonth, &pm.CardExpYear,
		&pm.CardFingerprint,
		&pm.IsDefault, &pm.DetachedAt, &pm.CreatedAt, &pm.UpdatedAt)
}

func (s *PostgresStore) List(ctx context.Context, tenantID, customerID string) ([]PaymentMethod, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT `+pmSelectCols+` FROM payment_methods
		WHERE tenant_id = $1 AND customer_id = $2 AND detached_at IS NULL
		ORDER BY is_default DESC, created_at DESC, id DESC`, tenantID, customerID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []PaymentMethod
	for rows.Next() {
		var pm PaymentMethod
		if err := scanPM(rows, &pm); err != nil {
			return nil, err
		}
		out = append(out, pm)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

func (s *PostgresStore) CustomersWithDefault(ctx context.Context, tenantID string, customerIDs []string) (map[string]bool, error) {
	out := make(map[string]bool, len(customerIDs))
	if len(customerIDs) == 0 {
		return out, nil
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT customer_id FROM payment_methods
		WHERE tenant_id = $1 AND customer_id = ANY($2::text[])
		  AND is_default AND detached_at IS NULL`, tenantID, customerIDs)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func (s *PostgresStore) Get(ctx context.Context, tenantID, paymentMethodID string) (PaymentMethod, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return PaymentMethod{}, err
	}
	defer postgres.Rollback(tx)

	var pm PaymentMethod
	if err := scanPM(tx.QueryRowContext(ctx, `
		SELECT `+pmSelectCols+` FROM payment_methods
		WHERE tenant_id = $1 AND id = $2`, tenantID, paymentMethodID), &pm); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PaymentMethod{}, errs.ErrNotFound
		}
		return PaymentMethod{}, err
	}
	return pm, tx.Commit()
}

// Upsert implements Store. On a card saved already it updates the card's
// details. Its rules:
//
// Default. Only a card that can be charged is made the default. makeDefault
// does so even when the card was saved before. Without it, a working default
// stays, and the new card is added beside it. A default the bank refused for
// good (domain.IsHardDecline) does not stay: the new card takes its place.
// Otherwise the customer's new card would never be charged (ADR-126).
//
// Removed. A late webhook can name a card the operator has removed since.
// Stripe never lets that card be used again, so the row stays as it is.
//
// Another customer's. Nothing is written, and domain.ErrCardOfAnotherCustomer
// names the owner.
//
// Same card again. Stripe gives a card a new ID each time the customer saves
// it. The older row with the same fingerprint is removed, and the new one
// takes over its default flag. A card without a fingerprint is not
// matched.
//
// Event. Nothing is queued when nothing the API shows has changed
// (changedForTheAPI), so a repeated webhook does not send one change twice.
// The event is saved with the card or not at all (ADR-131).
func (s *PostgresStore) Upsert(ctx context.Context, tenantID string, pm PaymentMethod, makeDefault bool, eventType string, extra map[string]any) (PaymentMethod, bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return PaymentMethod{}, false, err
	}
	defer postgres.Rollback(tx)

	// Save one card at a time for each customer. Stripe sends two webhooks for
	// one added card, almost together. Side by side, neither would see the
	// other's row, and one would fail on the unique index. If that was the one
	// with makeDefault, the old default would stay until Stripe sent it again.
	if err := lockCustomerCards(ctx, tx, tenantID, pm.CustomerID); err != nil {
		return PaymentMethod{}, false, err
	}

	// A card that was removed stays removed. Read under the lock, so a removal
	// that committed first is seen.
	var removed PaymentMethod
	switch err := scanPM(tx.QueryRowContext(ctx, `
		SELECT `+pmSelectCols+` FROM payment_methods
		WHERE tenant_id = $1 AND stripe_payment_method_id = $2
		  AND detached_at IS NOT NULL`,
		tenantID, pm.StripePaymentMethodID), &removed); {
	case err == nil:
		return removed, false, tx.Commit()
	case errors.Is(err, sql.ErrNoRows):
	default:
		return PaymentMethod{}, false, fmt.Errorf("check removed card: %w", err)
	}

	// Keep the card as it was, to see below whether this write changes it.
	var before PaymentMethod
	saved := true
	switch err := scanPM(tx.QueryRowContext(ctx, `
		SELECT `+pmSelectCols+` FROM payment_methods
		WHERE tenant_id = $1 AND stripe_payment_method_id = $2
		  AND detached_at IS NULL`,
		tenantID, pm.StripePaymentMethodID), &before); {
	case err == nil:
	case errors.Is(err, sql.ErrNoRows):
		saved = false
	default:
		return PaymentMethod{}, false, fmt.Errorf("read saved card: %w", err)
	}

	// Remove the customer's older row of the same card, and remember whether
	// it was the default, for the new row to be it.
	carryDefault := false
	if pm.CardFingerprint != "" {
		var oldDefault bool
		var oldID string
		switch err := tx.QueryRowContext(ctx, `
			SELECT id, is_default FROM payment_methods
			WHERE tenant_id = $1 AND customer_id = $2
			  AND card_fingerprint = $3
			  AND detached_at IS NULL
			  AND stripe_payment_method_id <> $4
			LIMIT 1`, tenantID, pm.CustomerID, pm.CardFingerprint, pm.StripePaymentMethodID,
		).Scan(&oldID, &oldDefault); {
		case err == nil:
			// Do it in this transaction, so no one sees the card twice.
			if _, err := tx.ExecContext(ctx, `
				UPDATE payment_methods
				SET detached_at = now(), is_default = false, updated_at = now()
				WHERE tenant_id = $1 AND id = $2`, tenantID, oldID); err != nil {
				return PaymentMethod{}, false, fmt.Errorf("dedupe-detach: %w", err)
			}
			carryDefault = oldDefault
		case errors.Is(err, sql.ErrNoRows):
			// No older row.
		default:
			return PaymentMethod{}, false, fmt.Errorf("dedupe lookup: %w", err)
		}
	}

	// See whether a default is left. If not, this card becomes it.
	var hasDefault bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM payment_methods
			WHERE tenant_id = $1 AND customer_id = $2
			  AND is_default = true AND detached_at IS NULL
		)`, tenantID, pm.CustomerID).Scan(&hasDefault); err != nil {
		return PaymentMethod{}, false, fmt.Errorf("check default: %w", err)
	}
	chargeable := pm.Chargeable()
	promote := chargeable && (!hasDefault || carryDefault)

	// Replace the default when the bank refused it for good on one of this
	// customer's invoices. Ask only when it would otherwise stay.
	replaceRefused := false
	if chargeable && !makeDefault && hasDefault && !carryDefault {
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM payment_methods pm
				JOIN invoices i ON i.tenant_id = pm.tenant_id AND i.customer_id = pm.customer_id
				JOIN invoice_charge_attempts a ON a.tenant_id = i.tenant_id AND a.invoice_id = i.id
					AND a.stripe_payment_method_id = pm.stripe_payment_method_id
				WHERE pm.tenant_id = $1 AND pm.customer_id = $2
				  AND pm.is_default AND pm.detached_at IS NULL
				  AND pm.stripe_payment_method_id <> $3
				  AND a.decline_code = ANY($4::text[]))`,
			tenantID, pm.CustomerID, pm.StripePaymentMethodID, domain.HardDeclineCodes(),
		).Scan(&replaceRefused); err != nil {
			return PaymentMethod{}, false, fmt.Errorf("check refused default: %w", err)
		}
	}
	// Clear the old default first: a unique index allows one for each
	// customer.
	force := chargeable && (makeDefault || replaceRefused)
	replacedDefault := false
	if force {
		res, err := tx.ExecContext(ctx, `
			UPDATE payment_methods SET is_default = false, updated_at = now()
			WHERE tenant_id = $1 AND customer_id = $2
			  AND is_default = true AND detached_at IS NULL
			  AND stripe_payment_method_id <> $3`,
			tenantID, pm.CustomerID, pm.StripePaymentMethodID)
		if err != nil {
			return PaymentMethod{}, false, fmt.Errorf("clear other default: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return PaymentMethod{}, false, fmt.Errorf("clear other default: %w", err)
		}
		replacedDefault = n > 0
		promote = true
	}

	var out PaymentMethod
	if err := scanPM(tx.QueryRowContext(ctx, `
		INSERT INTO payment_methods
			(tenant_id, customer_id, stripe_payment_method_id, type,
			 card_brand, card_last4, card_exp_month, card_exp_year,
			 card_fingerprint,
			 is_default, created_at, updated_at)
		VALUES ($1, $2, $3, $4, NULLIF($5,''), NULLIF($6,''),
		        NULLIF($7,0), NULLIF($8,0), NULLIF($9,''),
		        $10, now(), now())
		ON CONFLICT (tenant_id, livemode, stripe_payment_method_id) DO UPDATE
		SET card_brand       = EXCLUDED.card_brand,
		    card_last4       = EXCLUDED.card_last4,
		    card_exp_month   = EXCLUDED.card_exp_month,
		    card_exp_year    = EXCLUDED.card_exp_year,
		    card_fingerprint = COALESCE(EXCLUDED.card_fingerprint, payment_methods.card_fingerprint),
		    -- Kept, except when this attach takes the default (a setup flow,
		    -- or a refused default replaced): the old default was cleared
		    -- above, so this row must take its place or the customer would be
		    -- left with none.
		    is_default       = payment_methods.is_default OR $11,
		    updated_at       = now()
		-- The saved row is updated only when both hold:
		--   - it is not removed: a removed card is never made active again;
		--   - it is this customer's: this attach holds only this customer's
		--     card lock, and without the check it would rewrite the owner's
		--     row, and could leave this customer, whose default it cleared
		--     above, with no default card.
		-- Otherwise no row is returned, and the attach rolls back.
		WHERE payment_methods.detached_at IS NULL
		  AND payment_methods.customer_id = EXCLUDED.customer_id
		RETURNING `+pmSelectCols,
		tenantID, pm.CustomerID, pm.StripePaymentMethodID, pm.Type,
		pm.CardBrand, pm.CardLast4, pm.CardExpMonth, pm.CardExpYear,
		pm.CardFingerprint,
		promote, force), &out); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// No row came back, so the card is another customer's. It cannot
			// be this customer's removed card: that returned above, and a
			// removal needs the lock held here.
			var owner string
			if err := tx.QueryRowContext(ctx, `
				SELECT customer_id FROM payment_methods
				WHERE tenant_id = $1 AND stripe_payment_method_id = $2`,
				tenantID, pm.StripePaymentMethodID).Scan(&owner); err != nil {
				return PaymentMethod{}, false, fmt.Errorf("read the owner of card %s: %w", pm.StripePaymentMethodID, err)
			}
			return PaymentMethod{}, false, fmt.Errorf("%w (card %s, owner %s)",
				domain.ErrCardOfAnotherCustomer, pm.StripePaymentMethodID, owner)
		}
		return PaymentMethod{}, false, fmt.Errorf("upsert payment method: %w", err)
	}

	if eventType != "" && s.outbox != nil && (!saved || changedForTheAPI(before, out)) {
		if _, err := s.outbox.Enqueue(ctx, tx, tenantID, eventType, domain.PaymentMethodWebhookData(out.View(), extra)); err != nil {
			return PaymentMethod{}, false, fmt.Errorf("enqueue %s: %w", eventType, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return PaymentMethod{}, false, err
	}
	return out, replacedDefault, nil
}

// changedForTheAPI reports whether the write changed what the API and the
// events show of a saved card: the default flag or the card's details. Nothing
// else about it can change.
func changedForTheAPI(before, after PaymentMethod) bool {
	return before.IsDefault != after.IsDefault ||
		before.CardBrand != after.CardBrand || before.CardLast4 != after.CardLast4 ||
		before.CardExpMonth != after.CardExpMonth || before.CardExpYear != after.CardExpYear
}

// SetDefault implements Store. It takes the customer's card lock
// (lockCustomerCards).
func (s *PostgresStore) SetDefault(ctx context.Context, tenantID, customerID, paymentMethodID string) (PaymentMethod, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return PaymentMethod{}, err
	}
	defer postgres.Rollback(tx)

	if err := lockCustomerCards(ctx, tx, tenantID, customerID); err != nil {
		return PaymentMethod{}, err
	}

	// Refuse a method that cannot be charged, before the old default is
	// cleared.
	var target PaymentMethod
	if err := scanPM(tx.QueryRowContext(ctx, `
		SELECT `+pmSelectCols+` FROM payment_methods
		WHERE tenant_id = $1 AND customer_id = $2 AND id = $3 AND detached_at IS NULL`,
		tenantID, customerID, paymentMethodID), &target); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PaymentMethod{}, errs.ErrNotFound
		}
		return PaymentMethod{}, fmt.Errorf("read payment method: %w", err)
	}
	if !target.Chargeable() {
		return PaymentMethod{}, errs.InvalidState("Hardcount charges cards only, so this payment method can't be the default. Send the customer a setup link to add a card.")
	}

	// Clear the old default first: a unique index allows one for each
	// customer, and Postgres checks it row by row.
	if _, err := tx.ExecContext(ctx, `
		UPDATE payment_methods SET is_default = false, updated_at = now()
		WHERE tenant_id = $1 AND customer_id = $2
		  AND is_default = true AND detached_at IS NULL
		  AND id <> $3`, tenantID, customerID, paymentMethodID); err != nil {
		return PaymentMethod{}, fmt.Errorf("clear existing default: %w", err)
	}

	var out PaymentMethod
	if err := scanPM(tx.QueryRowContext(ctx, `
		UPDATE payment_methods SET is_default = true, updated_at = now()
		WHERE tenant_id = $1 AND customer_id = $2 AND id = $3
		  AND detached_at IS NULL
		RETURNING `+pmSelectCols,
		tenantID, customerID, paymentMethodID), &out); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PaymentMethod{}, errs.ErrNotFound
		}
		return PaymentMethod{}, fmt.Errorf("set default: %w", err)
	}

	return out, tx.Commit()
}

// DetachAndRebalance implements Store. One transaction does both, so a
// customer with a card that can be charged always has a default.
func (s *PostgresStore) DetachAndRebalance(ctx context.Context, tenantID, customerID, paymentMethodID string) (PaymentMethod, *PaymentMethod, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return PaymentMethod{}, nil, err
	}
	defer postgres.Rollback(tx)

	// Take the customer's card lock, so no other change to their cards runs
	// meanwhile.
	if err := lockCustomerCards(ctx, tx, tenantID, customerID); err != nil {
		return PaymentMethod{}, nil, err
	}

	// Read this before the UPDATE clears the flag. The lock above keeps it
	// true.
	var wasDefault bool
	if err := tx.QueryRowContext(ctx, `
		SELECT is_default FROM payment_methods
		WHERE tenant_id = $1 AND customer_id = $2 AND id = $3`,
		tenantID, customerID, paymentMethodID).Scan(&wasDefault); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PaymentMethod{}, nil, errs.ErrNotFound
		}
		return PaymentMethod{}, nil, fmt.Errorf("read payment method: %w", err)
	}

	var detached PaymentMethod
	if err := scanPM(tx.QueryRowContext(ctx, `
		UPDATE payment_methods
		SET detached_at = COALESCE(detached_at, now()),
		    is_default  = false,
		    updated_at  = now()
		WHERE tenant_id = $1 AND customer_id = $2 AND id = $3
		RETURNING `+pmSelectCols,
		tenantID, customerID, paymentMethodID), &detached); err != nil {
		return PaymentMethod{}, nil, fmt.Errorf("detach: %w", err)
	}

	var newDefault *PaymentMethod
	if wasDefault {
		// Make the newest card that can be charged the default. No row means
		// none is left, and the customer has no default.
		//
		// Under the lock, no card can be removed between the subquery and the
		// UPDATE. detached_at IS NULL is there all the same: a removed card
		// must never be the default.
		var nd PaymentMethod
		err := scanPM(tx.QueryRowContext(ctx, `
			UPDATE payment_methods SET is_default = true, updated_at = now()
			WHERE tenant_id = $1 AND customer_id = $2 AND detached_at IS NULL AND id = (
			    SELECT id FROM payment_methods
			    WHERE tenant_id = $1 AND customer_id = $2 AND detached_at IS NULL
			      AND type = $3
			    ORDER BY created_at DESC, id DESC
			    LIMIT 1
			)
			RETURNING `+pmSelectCols,
			tenantID, customerID, domain.ChargeablePaymentMethodType), &nd)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return PaymentMethod{}, nil, fmt.Errorf("promote replacement default: %w", err)
		}
		if err == nil {
			newDefault = &nd
		}
	}

	if err := tx.Commit(); err != nil {
		return PaymentMethod{}, nil, err
	}
	return detached, newDefault, nil
}

// lockCustomerCards takes the customer's card lock on tx, held until tx ends.
// Everything that can change which card is the default takes it first.
//
// Without it, two changes at once would not see each other. One would fail on
// the unique index, or a removal would make a card the default that another
// has just removed.
//
// It is not the credit ledger's lock; that one has another key.
func lockCustomerCards(ctx context.Context, tx *sql.Tx, tenantID, customerID string) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"payment_methods:"+tenantID+":"+customerID); err != nil {
		return fmt.Errorf("acquire payment method lock: %w", err)
	}
	return nil
}

var _ Store = (*PostgresStore)(nil)
