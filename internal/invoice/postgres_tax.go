package invoice

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tax"
)

// The tax work left after an invoice is issued: its commit at the tax provider, and its reversal.

// SetTaxTransaction saves the ID of the invoice's transaction at Stripe Tax,
// and the transaction's lines. A later reversal needs the ID, and a credit
// note's tax is split over the lines (ADR-143).
//
// lines is nil when they could not be read. Lines that are already stored for
// this transaction are then kept, because Stripe never changes them. Without
// any, the invoice's credit notes are reversed as one amount.
func (s *PostgresStore) SetTaxTransaction(ctx context.Context, tenantID, id, taxTransactionID string, lines []domain.TaxTransactionLine) error {
	var linesJSON []byte
	if lines != nil {
		var err error
		if linesJSON, err = json.Marshal(lines); err != nil {
			return fmt.Errorf("encode tax transaction lines: %w", err)
		}
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	// Clear the wait that a failed commit set (DeferTaxWork).
	_, err = tx.ExecContext(ctx, `UPDATE invoices SET tax_transaction_id = $1,
			tax_transaction_lines = COALESCE($2::jsonb, CASE WHEN tax_transaction_id = $1 THEN tax_transaction_lines END),
			tax_next_retry_at = NULL, updated_at = $3
		WHERE id = $4`,
		taxTransactionID, linesJSON, clock.Now(ctx), id)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// ListPendingTaxCommit implements Store. It lists every status but draft,
// because an invoice can be paid or voided before its tax is recorded.
// Service.RetryPendingTaxCommit commits each one.
//
// An invoice is listed until its calculation expires
// (tax.CalculationUsableUntilSQL, 90 days after it was made), because Stripe
// accepts the commit until then. After that the tax must be worked out again
// by hand. An invoice without a stored calculation is listed for 24 hours
// after its last write.
//
// Invoices that never failed come first, then those that have waited longest.
// The list is across tenants, so one tenant's failing invoices do not hold
// back the others.
func (s *PostgresStore) ListPendingTaxCommit(ctx context.Context, batch int, livemode bool) ([]domain.Invoice, error) {
	if batch <= 0 {
		batch = 50
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT `+invCols+` FROM invoices i
		WHERE i.livemode = $1
		  -- NOT only 'finalized': on the synchronous finalize+auto-charge path
		  -- the invoice flips to 'paid' in the same flow before any scheduler
		  -- tick, so a finalized-only filter misses that orphan and a later
		  -- credit-note/void can't reverse its tax (the reversal guards key on
		  -- a non-empty tax_transaction_id) → the tenant over-remits. CommitTax
		  -- is status-agnostic + idempotent, so re-committing a paid/voided row
		  -- is safe; the expiry predicate below bounds it to the calculation's life.
		  AND i.status IN ('finalized', 'paid', 'voided', 'uncollectible')
		  AND i.tax_provider = 'stripe_tax'
		  AND COALESCE(i.tax_calculation_id, '') <> ''
		  AND COALESCE(i.tax_transaction_id, '') = ''
		  -- A voided invoice only if it was issued: a voided draft was never
		  -- a sale, and the reversal sweep would reverse its commit. issued_at
		  -- does not tell (an operator's draft has it from creation);
		  -- bill_to_snapshot does: stampIssuedPartiesTx writes it on every
		  -- issue (ADR-109). The other statuses were all issued, and one issued
		  -- before migration 0177 has no bill_to_snapshot, so only voided rows
		  -- are checked.
		  AND (i.status <> 'voided' OR i.bill_to_snapshot IS NOT NULL)
		  AND COALESCE(
		        (SELECT `+tax.CalculationUsableUntilSQL+`
		           FROM tax_calculations c
		          WHERE c.tenant_id = i.tenant_id AND c.provider_ref = i.tax_calculation_id
		          ORDER BY c.created_at ASC LIMIT 1),
		        i.updated_at + interval '24 hours') > now()
		  AND (i.tax_next_retry_at IS NULL OR i.tax_next_retry_at <= now())
		ORDER BY i.tax_next_retry_at ASC NULLS FIRST, i.updated_at ASC
		LIMIT $2
	`, livemode, batch)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []domain.Invoice
	for rows.Next() {
		var inv domain.Invoice
		if err := rows.Scan(s.scanInvDest(&inv)...); err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

// ListPendingTaxReversal implements Store. Until the tax is reversed, the
// tenant reports tax on a sale that was voided.
//
// It has no time limit, unlike ListPendingTaxCommit, because Stripe accepts a
// reversal at any time (ADR-111). A reversal that keeps failing, for example
// because Stripe is no longer connected, is tried again until it works, and
// each failure is logged. DeferTaxWork spaces the tries, and keeps failing
// invoices from holding back the others.
//
// Trying again is safe: every reversal of an invoice has the reference
// inv_taxrev_<id>, and Stripe allows a reference once.
func (s *PostgresStore) ListPendingTaxReversal(ctx context.Context, batch int, livemode bool) ([]domain.Invoice, error) {
	if batch <= 0 {
		batch = 50
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT `+invCols+` FROM invoices i
		WHERE i.livemode = $1
		  -- VOIDED ONLY (ADR-111). A write-off has no tax leg, so an
		  -- uncollectible invoice has nothing pending. No hole:
		  -- uncollectible -> voided is a permitted transition and the void
		  -- bumps updated_at, so a failed void-path reversal is still swept.
		  AND i.status = 'voided'
		  AND i.tax_provider = 'stripe_tax'
		  AND COALESCE(i.tax_transaction_id, '') <> ''
		  AND i.tax_reversed_at IS NULL
		  AND (i.tax_next_retry_at IS NULL OR i.tax_next_retry_at <= now())
		ORDER BY i.tax_next_retry_at ASC NULLS FIRST, i.updated_at ASC
		LIMIT $2
	`, livemode, batch)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []domain.Invoice
	for rows.Next() {
		var inv domain.Invoice
		if err := rows.Scan(s.scanInvDest(&inv)...); err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

// DeferTaxWork implements Store. It does not change updated_at, because the
// wait grows with the time since the invoice's last write (tax.NextTry).
// SetTaxTransaction and MarkTaxReversed clear the wait.
func (s *PostgresStore) DeferTaxWork(ctx context.Context, tenantID, id string, next time.Time) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	// Write only while the commit or the reversal is still to do. Another
	// process can finish it after the list was read, and nothing would clear a
	// wait written then.
	if _, err := tx.ExecContext(ctx, `
		UPDATE invoices SET tax_next_retry_at = $1
		WHERE id = $2 AND status <> 'draft'
		  AND (COALESCE(tax_transaction_id, '') = ''
		       OR (status = 'voided' AND tax_reversed_at IS NULL))`, next, id); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkTaxReversed implements Store. Calling it again changes nothing.
func (s *PostgresStore) MarkTaxReversed(ctx context.Context, tenantID, id string) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	if _, err := tx.ExecContext(ctx,
		`UPDATE invoices SET tax_reversed_at = $1, tax_next_retry_at = NULL WHERE id = $2 AND tax_reversed_at IS NULL`,
		clock.Now(ctx), id,
	); err != nil {
		return err
	}
	return tx.Commit()
}
