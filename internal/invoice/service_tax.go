package invoice

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/tax"
)

// The tax work left after an invoice is issued: reversing its tax, and trying a failed commit or reversal again.

// reverseInvoiceTax reverses the upstream tax transaction for an invoice being
// voided: the void changes what was supplied. NOT for a write-off, which
// changes only who paid (ADR-111). A credit note reverses its own share
// through ReverseTax under its own reference (creditnote/service.go).
//
// Best-effort: a transient failure logs but does NOT block the status
// transition — the invoice is the operator's primary record and must stay
// flippable even if upstream is unreachable.
//
// Reverses only the portion NOT already reversed by prior credit notes. A
// finalized-unpaid invoice can have credit notes, each of which already fired
// its own ModePartial reversal for its gross slice; an unconditional ModeFull
// here would double-reverse that slice and under-remit the tenant's output
// tax. The remaining un-reversed gross = total − Σ(issued credit-note
// totals), read by IssuedCreditedCents.
// INVARIANT (guarded by this code, enforced by the reader): tax is
// reversed ONLY by credit notes — payments and applied customer credit reduce
// amount_due WITHOUT reversing tax — so the credited total, not amount_due, is
// the basis. Equals total when no credit note exists (→ ModeFull, unchanged);
// zero when fully credit-noted (skip).
//
// An invoice with no committed upstream transaction (TaxTransactionID empty)
// has nothing to reverse.
func (s *Service) reverseInvoiceTax(ctx context.Context, tenantID string, inv domain.Invoice, reference string) error {
	if inv.TaxTransactionID == "" {
		return nil
	}
	req := tax.ReversalRequest{
		OriginalTransactionID: inv.TaxTransactionID,
		Reference:             reference,
		InvoiceID:             inv.ID,
		Mode:                  tax.ReversalModeFull,
	}
	// Remaining un-reversed gross = total minus what prior CREDIT NOTES already
	// reversed. ONLY credit notes reverse tax — both card payments AND applied
	// customer credit reduce amount_due WITHOUT reversing tax — so read
	// the credited total. amount_paid + amount_due would UNDER-reverse an
	// invoice customer credit was applied to. With no credit note this is the full total → ModeFull (unchanged); fully
	// credit-noted → zero, nothing to reverse.
	if inv.TotalAmountCents > 0 {
		creditNoted, cerr := s.creditNotes.IssuedCreditedCents(ctx, tenantID, inv.ID)
		if cerr != nil {
			// Fail, never guess: the amount-due proxy UNDER-reverses when
			// customer credit was applied, and the short reversal would be
			// filed for good under the one inv_taxrev_<id> reference. Failing
			// leaves tax_reversed_at NULL, so RetryPendingTaxReversal re-drives
			// it with the real credited total.
			return fmt.Errorf("read credit-noted total for tax reversal: %w", cerr)
		}
		remainingGross := inv.TotalAmountCents - creditNoted
		if remainingGross < 0 {
			remainingGross = 0
		}
		if remainingGross <= 0 {
			// Fully credit-noted: nothing for THIS reference to reverse. Each
			// credit note already reversed its own slice under its OWN reference
			// (cn_<id>), with its own retry/recovery (the creditnote path) — so
			// reversing nothing here is correct, not a hidden failure. Terminal
			// success: stamp tax_reversed_at so the sweep stops re-scanning the
			// row (it carries a tax_transaction_id but the inv_taxrev slice is 0).
			s.markTaxReversed(ctx, tenantID, inv.ID)
			return nil
		}
		if remainingGross < inv.TotalAmountCents {
			req.Mode = tax.ReversalModePartial
			req.GrossAmountCents = remainingGross
		}
	}
	res, err := s.taxReverser.ReverseTax(ctx, tenantID, req)
	if err == nil && (res == nil || res.TransactionID == "") {
		// Treat an answer with neither a transaction id nor an error as a
		// failure: nothing shows that the tax was reversed, and stamping
		// tax_reversed_at would stop RetryPendingTaxReversal from ever trying
		// again.
		err = errors.New("the tax provider returned no reversal transaction")
	}
	if err != nil {
		// Leave tax_reversed_at NULL: RetryPendingTaxReversal (the scheduler
		// sweep, symmetric sibling of #267's RetryPendingTaxCommit) re-drives
		// this: on the next tick after a failure at status change, and after
		// the wait deferTaxWork sets when the failure is in the sweep itself.
		// The re-drive converges via the request's
		// Idempotency-Key (hardcount_tax_rev_<ref>): within Stripe's cache window a
		// retry returns the original reversal (a true no-op), and the stable
		// `inv_taxrev_<id>` Reference prevents a duplicate reversal from ever
		// being created. (A retry after the idempotency cache expires for a
		// reversal that already succeeded would get a reference-already-used
		// rejection — surfaced as this same loud ERROR, never a double-reverse.)
		// ERROR (not WARN) so a sustained failure is alertable and the
		// manual-reconcile path has a loud signal.
		slog.ErrorContext(ctx, "tax reversal failed on invoice status change — invoice updated locally; recovery sweep will retry",
			"invoice_id", inv.ID,
			"tax_transaction_id", inv.TaxTransactionID,
			"reference", reference,
			"reversal_mode", string(req.Mode),
			"error", err)
		return err
	}
	// Reversal confirmed upstream — stamp the marker so the sweep drops this row.
	s.markTaxReversed(ctx, tenantID, inv.ID)
	return nil
}

// markTaxReversed records that an invoice's upstream tax transaction has been
// reversed (or needed no reversal), clearing it from the RetryPendingTaxReversal
// sweep. Best-effort: a failed stamp leaves the row in the sweep, which re-drives
// the (idempotent) reversal until the stamp sticks — the same self-healing shape
// as the commit reconciler.
//
// Stripe has reversed by now, so it is written also when the caller's time is
// used up (run.Record).
func (s *Service) markTaxReversed(ctx context.Context, tenantID, invoiceID string) {
	ctx, cancel := run.Record(ctx)
	defer cancel()
	if err := s.store.MarkTaxReversed(ctx, tenantID, invoiceID); err != nil {
		slog.WarnContext(ctx, "failed to stamp tax_reversed_at; recovery sweep will re-confirm",
			"invoice_id", invoiceID, "error", err)
	}
}

// RetryPendingTaxCommit recovers the orphan state where CommitTax created the
// Stripe tax_transaction at finalize but the local tax_transaction_id write
// failed (or the process crashed between the two). Those invoices are
// finalized with a calculation id but no transaction id — tax
// was charged and reported upstream, but Hardcount can't reverse it on a later void
// (the reversal guard keys on tax_transaction_id). Re-committing is safe:
// while Stripe holds CommitTax's idempotency key (24 hours) it returns the
// ORIGINAL transaction (never a duplicate), and CommitTax persists it.
// Self-healing — a re-commit whose persist fails again is simply picked up on
// the next tick until it sticks; once persisted the invoice falls out of the
// scan.
//
// It also commits an invoice whose commit never reached Stripe (a key that
// cannot write tax transactions, a Stripe Tax incident), any time until the
// calculation expires (ListPendingTaxCommit). A commit that fails here waits
// before its next try (deferTaxWork), so it is not retried on every tick.
//
// Runs on the scheduler tick. Per-row errors collected, not aborted-on.
func (s *Service) RetryPendingTaxCommit(ctx context.Context, batch int) (int, []error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return 0, []error{err}
	}
	orphans, err := s.store.ListPendingTaxCommit(ctx, batch, livemode)
	if err != nil {
		return 0, []error{fmt.Errorf("list pending tax commits: %w", err)}
	}
	var errsOut []error
	recovered := 0
	for _, inv := range orphans {
		// Shutdown or a lost lease: stop before the next row. No error, as in
		// collectOne, so one stop is not counted as a failed row per
		// remaining row: the next tick lists them again.
		if ctx.Err() != nil {
			return recovered, errsOut
		}
		rowCtx, cancel := s.rowContext(ctx)
		err := s.taxCommitter.CommitTax(rowCtx, inv.TenantID, inv.ID, inv.TaxCalculationID)
		cancel()
		if err != nil {
			errsOut = append(errsOut, fmt.Errorf("re-commit tax for invoice %s: %w", inv.ID, err))
			s.deferTaxWork(ctx, inv)
			continue
		}
		recovered++
	}
	return recovered, errsOut
}

// rowBudget bounds one row of a tax sweep: a call to Stripe Tax (92s at its
// limit) and its write. The sweep goes on with the next row.
const rowBudget = 5 * time.Minute

// rowContext is the context of one row of a sweep (the tax sweeps, the
// withdrawal of abandoned top-ups): rowBudget, and one instant for the
// invoice's work; the tick binds none.
func (s *Service) rowContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return run.Limit(clock.EnsureEffectiveNow(ctx, s.clock), rowBudget)
}

// deferTaxWork records the wait after a failed commit or reversal. On the
// real clock: the sweeps run on it, and the lists compare with now(). A failed
// write is only logged; the invoice is then retried on the next run. Nothing
// is recorded once ctx, the sweep's, has ended: the stop is not the invoice's
// failure.
func (s *Service) deferTaxWork(ctx context.Context, inv domain.Invoice) {
	if ctx.Err() != nil {
		return
	}
	ctx, cancel := run.Record(ctx)
	defer cancel()
	now := time.Now().UTC() //nolint:forbidigo // wall-clock: the tax sweeps' lists compare with now()
	if err := s.store.DeferTaxWork(ctx, inv.TenantID, inv.ID, tax.NextTry(now, inv.UpdatedAt)); err != nil {
		slog.WarnContext(ctx, "could not record the wait before the next tax commit or reversal attempt; it is retried on the next run",
			"invoice_id", inv.ID, "error", err)
	}
}

// RetryPendingTaxReversal recovers voided stripe_tax invoices
// whose upstream tax reversal failed at the void (a transient Stripe
// error left the transaction reported as collected → the tenant over-remits).
// The symmetric sibling of RetryPendingTaxCommit. Each is re-driven through
// reverseInvoiceTax — idempotent at Stripe (the invoice-stable inv_taxrev_<id>
// reference dedups), and it stamps tax_reversed_at on success so the row falls
// out of the next scan. Self-healing: a re-reversal whose stamp fails again is
// picked up next tick. A reversal that fails here waits before its next try
// (deferTaxWork), so it is not retried on every tick.
//
// Runs on the scheduler tick. Per-row errors collected, not aborted-on.
func (s *Service) RetryPendingTaxReversal(ctx context.Context, batch int) (int, []error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return 0, []error{err}
	}
	pending, err := s.store.ListPendingTaxReversal(ctx, batch, livemode)
	if err != nil {
		return 0, []error{fmt.Errorf("list pending tax reversals: %w", err)}
	}
	var errsOut []error
	recovered := 0
	for _, inv := range pending {
		if ctx.Err() != nil {
			return recovered, errsOut // as in RetryPendingTaxCommit
		}
		// reverseInvoiceTax already logs an ERROR + leaves tax_reversed_at NULL
		// on failure (re-scanned once its wait is over); aggregate the error
		// for the return.
		rowCtx, cancel := s.rowContext(ctx)
		rerr := s.reverseInvoiceTax(rowCtx, inv.TenantID, inv, "inv_taxrev_"+inv.ID)
		cancel()
		if rerr != nil {
			errsOut = append(errsOut, fmt.Errorf("re-reverse tax for invoice %s: %w", inv.ID, rerr))
			s.deferTaxWork(ctx, inv)
			continue
		}
		recovered++
	}
	return recovered, errsOut
}
