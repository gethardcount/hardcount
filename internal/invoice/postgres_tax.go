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

// SetTaxTransaction persists the upstream tax_transaction reference
// (Stripe: tx_xxx) after a successful CommitTax, with the transaction's lines.
// The credit note reversal path keys the reversal on the transaction id, and
// splits a note's tax over the lines (ADR-143). Nil lines mean the read of
// the lines failed. Lines already stored for this same transaction are then
// kept: Stripe never changes a transaction's lines, and a second commit (the
// finalize-time commit and the commit sweep at once) must not drop them.
// Otherwise the column is NULL, and the invoice's notes are reversed as flat
// amounts.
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

	// tax_next_retry_at is cleared with it: the commit sweep's back-off for
	// this invoice is over (DeferTaxWork).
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

// ListPendingTaxCommit finds finalized/paid/voided/uncollectible stripe_tax
// invoices whose tax Stripe Tax worked out (tax_calculation_id set) but whose
// tax_transaction_id never got persisted.
// Includes non-finalized terminals because the orphan can outlive 'finalized'
// when finalize + auto-charge run synchronously (billOnePeriod) and flip the
// invoice to 'paid' before the reconciler's first scan — the orphan state
// left when
// CommitTax's Stripe commit succeeded upstream but the local SetTaxTransaction
// write failed (or the process crashed in between). Powers the commit
// reconciler, which re-commits each to recover the transaction id (while
// Stripe holds the idempotency key, 24 hours, it returns the original
// transaction, never a duplicate; for a later re-commit see
// tax.StripeTaxProvider.Commit).
//
// Bounded by the calculation's own expiry (tax.CalculationUsableUntilSQL, the
// instant the engine's expiry guard uses): Stripe accepts a commit for 90
// days after the calculation was made, so an invoice whose commit kept
// failing (a key that cannot record tax, a Stripe Tax incident) is committed
// whenever the cause is fixed within that time. Past the expiry the guard
// refuses the commit, so the row is dropped; it needs a manual tax re-calc.
// An invoice with no recorded calculation keeps the earlier bound, 24 hours
// after its last write. Before, every invoice had that 24-hour bound, from a
// mistaken reading of Stripe's limit, and a commit that failed for longer than
// a day was never reported.
//
// A commit that fails is not retried on the next tick: the sweep moves the
// invoice's tax_next_retry_at forward (DeferTaxWork), and the list takes
// invoices never deferred first, then the longest-waiting. The list is across
// tenants, so without that one tenant's failing invoices held its head.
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

// ListPendingTaxReversal finds voided stripe_tax invoices that
// still carry a committed tax_transaction_id but have tax_reversed_at NULL — a
// reversal that failed (transient Stripe error) or never completed, leaving the
// upstream transaction reported as collected → the tenant over-remits. Powers
// RetryPendingTaxReversal, the symmetric sibling of the #267 commit reconciler.
//
// NOT time-bounded, and that is the difference from ListPendingTaxCommit.
//
// The commit sweep stops at a real ceiling: the Stripe Tax calculation's own
// expiry (its expires_at, 90 days after it is made). After it a re-commit is
// impossible, so a row past it is unrecoverable and skipping it costs
// nothing. A REVERSAL has no such ceiling: it stays possible forever.
//
// Both sweeps once carried an `updated_at > now() - 24h` window. On the
// commit sweep it was taken for that ceiling, wrongly: 24 hours is the life
// of a Stripe idempotency key, not of a calculation. This sweep carried the
// same 24h, for anti-churn plus a one-time grandfather of pre-0122 voids.
// The cost of that was measured on the live
// database while writing ADR-111: 4 voided invoices holding $46.69 of
// committed tax, each with tax_reversed_at NULL and each past the window —
// permanently stranded, silently, with the tenant over-remitting real money
// and no surface anywhere naming them. The "loud ERROR at the inline
// failure" the window relied on as the operator signal had scrolled out of
// the logs months earlier; aging out is not a recovery model when nothing
// durable records what aged out.
//
// Removing the window is safe because the set is self-draining and the drive
// is idempotent: success stamps tax_reversed_at and the row leaves for good,
// and the invoice-stable `inv_taxrev_<id>` reference dedups at Stripe, so a
// row that WAS reversed but failed to stamp re-confirms harmlessly and stamps
// out on the next tick. That also retires the grandfather rationale — a
// pre-0122 void reversed inline simply re-confirms once and drops out. The
// remaining predicates (voided + committed transaction + NULL stamp) already
// bound the set to what genuinely needs work, and ORDER BY + LIMIT bound the
// batch.
//
// Two cases now retry forever instead of aging out: the mode-drift limitation
// below, which Stripe rejects on every re-drive, and a tenant that has
// disconnected Stripe while an invoice Stripe Tax taxed still owes its
// reversal (the reversal goes to the provider that made the document, whatever
// the tenant has selected since). Each is an ERROR on every try rather
// than silent money loss — the honest trade, and the same direction as every
// other no-silent-fallback call on this path. A failing row backs off
// (DeferTaxWork: tax_next_retry_at), so it is retried at most twice a day
// once it has failed for four days, and never holds the head of this list.
//
// LIMITATION (mode-drift): reverseInvoiceTax recomputes the reversal amount
// (total − credited) on each re-drive. If the invoice's credit-noted total
// CHANGES after the status flip while a reversal is pending-failed (e.g. an
// operator issues a credit note on an uncollectible invoice), the re-drive's
// body differs under the SAME idempotency key and Stripe rejects it — surfaced
// as the loud ERROR on every try (→ manual reconcile), never a silent corruption.
// We deliberately do NOT vary the key by mode/amount: the G1 fix relies on the
// stable `inv_taxrev_<id>` reference to dedup an uncollectible-then-void pair to
// ONE reversal, so a mode-keyed scheme would reintroduce that double-reversal
// under-remit. Snapshotting the request body at status-change time is the clean
// fix if a real tax-filing DP hits this; deferred (pre-existing to the
// same-reference design, and zero live tax tenants today).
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

// DeferTaxWork moves an invoice's tax_next_retry_at to next after its tax
// commit or tax reversal failed in a sweep, so the pending lists skip it until
// then and take other invoices first. It writes nothing when that work is no
// longer owed. It deliberately leaves updated_at alone:
// the wait grows with the time since the invoice's last write (see
// tax.NextTry). The write that completes the work clears the column
// (SetTaxTransaction, MarkTaxReversed).
func (s *PostgresStore) DeferTaxWork(ctx context.Context, tenantID, id string, next time.Time) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	// Only while the work is still owed: a commit (no transaction recorded
	// yet) or a voided invoice's reversal (not stamped yet). The work can
	// finish between the sweep's read and this write (the finalize-time
	// commit, or another replica at a handover); a wait written then would
	// sit on a finished invoice, where nothing clears it.
	if _, err := tx.ExecContext(ctx, `
		UPDATE invoices SET tax_next_retry_at = $1
		WHERE id = $2 AND status <> 'draft'
		  AND (COALESCE(tax_transaction_id, '') = ''
		       OR (status = 'voided' AND tax_reversed_at IS NULL))`, next, id); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkTaxReversed stamps tax_reversed_at once the upstream reversal is confirmed
// (or there was nothing to reverse), dropping the invoice from the reversal
// sweep. Idempotent: the `IS NULL` guard makes a re-confirm a no-op.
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
