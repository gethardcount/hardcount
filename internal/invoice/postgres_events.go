package invoice

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// Every invoice.* webhook event is queued in the transaction of its change
// (ADR-040), with the invoice as that transaction leaves it (ADR-131). So the
// event cannot be lost after the change has committed. When it cannot be
// queued, the change fails.

// enqueueInvoiceEventTx queues eventType with inv and extra as its data.
// Without an outbox, as in unit tests, it queues nothing (SetOutboxEnqueuer).
func (s *PostgresStore) enqueueInvoiceEventTx(ctx context.Context, tx *sql.Tx, tenantID, eventType string, inv domain.Invoice, extra map[string]any) error {
	if s.outbox == nil {
		return nil
	}
	if _, err := s.outbox.Enqueue(ctx, tx, tenantID, eventType, domain.InvoiceWebhookData(inv, extra)); err != nil {
		return fmt.Errorf("enqueue %s: %w", eventType, err)
	}
	return nil
}

// bornFinalizedTx is the last step of every invoice insert. It queues
// invoice.finalized for an invoice that is inserted finalized, as at a
// period's end or a cancel. A draft gets the event from finalizedTx.
func (s *PostgresStore) bornFinalizedTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice) error {
	if inv.Status != domain.InvoiceFinalized {
		return nil
	}
	return s.enqueueInvoiceEventTx(ctx, tx, tenantID, domain.EventInvoiceFinalized, inv, nil)
}

// finalizedTx is the last step of every write that finalizes a draft. It gives
// the invoice a hosted-page token if it has none, queues invoice.finalized and
// returns the invoice. inv must be the row as it is after the update.
func (s *PostgresStore) finalizedTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice) (domain.Invoice, error) {
	inv, err := s.mintPublicTokenTx(ctx, tx, inv)
	if err != nil {
		return domain.Invoice{}, err
	}
	if err := s.enqueueInvoiceEventTx(ctx, tx, tenantID, domain.EventInvoiceFinalized, inv, nil); err != nil {
		return domain.Invoice{}, err
	}
	return inv, nil
}

// mintPublicTokenTx gives the invoice a hosted-page token when it has none,
// and returns the invoice. It does not change updated_at, which the finalize
// has just set.
func (s *PostgresStore) mintPublicTokenTx(ctx context.Context, tx *sql.Tx, inv domain.Invoice) (domain.Invoice, error) {
	if inv.PublicToken != "" {
		return inv, nil
	}
	encToken, tokenHash := s.encodeToken(GeneratePublicToken())
	// Go by the hash. An invoice whose token could not be encrypted has a hash
	// but no readable token, and keeps it.
	var out domain.Invoice
	err := tx.QueryRowContext(ctx, `
		UPDATE invoices SET public_token_encrypted = $1, public_token_hash = $2
		WHERE id = $3 AND public_token_hash IS NULL
		RETURNING `+invCols,
		postgres.NullableString(encToken), tokenHash, inv.ID,
	).Scan(s.scanInvDest(&out)...)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return inv, nil
	case postgres.IsUniqueViolation(err):
		// Two equal tokens would open the wrong invoice. That does not happen
		// in practice, so fail.
		return domain.Invoice{}, fmt.Errorf("mint public token: collision: %w", err)
	case err != nil:
		return domain.Invoice{}, fmt.Errorf("mint public token: %w", err)
	}
	return out, nil
}
