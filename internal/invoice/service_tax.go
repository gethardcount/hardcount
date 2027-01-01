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

// reverseInvoiceTax reverses the tax of a voided invoice at Stripe Tax and
// records that it did. An invoice whose tax was never recorded there has
// nothing to reverse. A write-off reverses none, because the sale stands
// (ADR-111).
//
// Credit notes reverse their own share of the tax, with their own references.
// So this reverses the rest: the total less the issued credit notes. It does
// not go by the amount due, because payments and credit lower that and reverse
// no tax.
//
// The caller has already voided the invoice, and an error does not undo that.
// RetryPendingTaxReversal tries again.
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
	// What is left is all of it (full mode), a part, or nothing.
	if inv.TotalAmountCents > 0 {
		creditNoted, cerr := s.creditNotes.IssuedCreditedCents(ctx, tenantID, inv.ID)
		if cerr != nil {
			// Without the sum of the credit notes the amount is not known. Do
			// not guess: Stripe accepts one reversal under this reference, so
			// a wrong amount could not be put right.
			return fmt.Errorf("read credit-noted total for tax reversal: %w", cerr)
		}
		remainingGross := inv.TotalAmountCents - creditNoted
		if remainingGross < 0 {
			remainingGross = 0
		}
		if remainingGross <= 0 {
			// The credit notes cover the whole invoice, and each reverses its
			// own share and retries it itself. Record this as done, so that
			// the invoice leaves the list of pending reversals.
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
		// No transaction ID means that nothing shows the tax was reversed.
		// Treat it as a failure, so that it is tried again.
		err = errors.New("the tax provider returned no reversal transaction")
	}
	if err != nil {
		// Leave tax_reversed_at NULL, so RetryPendingTaxReversal tries again.
		// The tax cannot be reversed twice, because Stripe accepts the
		// reference once. When an earlier try did succeed, the provider finds
		// that reversal (tax.StripeTaxProvider.Reverse).
		slog.ErrorContext(ctx, "tax reversal failed on invoice status change — invoice updated locally; recovery sweep will retry",
			"invoice_id", inv.ID,
			"tax_transaction_id", inv.TaxTransactionID,
			"reference", reference,
			"reversal_mode", string(req.Mode),
			"error", err)
		return err
	}
	s.markTaxReversed(ctx, tenantID, inv.ID)
	return nil
}

// markTaxReversed records that the invoice's tax was reversed, or needed no
// reversal. When the write fails, RetryPendingTaxReversal reverses and records
// it again, which changes nothing at Stripe. Stripe has reversed by now, so it
// is written also when ctx has ended (run.Record).
func (s *Service) markTaxReversed(ctx context.Context, tenantID, invoiceID string) {
	ctx, cancel := run.Record(ctx)
	defer cancel()
	if err := s.store.MarkTaxReversed(ctx, tenantID, invoiceID); err != nil {
		slog.WarnContext(ctx, "failed to stamp tax_reversed_at; recovery sweep will re-confirm",
			"invoice_id", invoiceID, "error", err)
	}
}

// RetryPendingTaxCommit records the tax of issued invoices that have a
// calculation but no transaction ID. Either the commit at Stripe Tax failed,
// or it succeeded and its ID was not saved. Without the ID, a later void or
// credit note could not reverse the tax.
//
// Committing again is safe: Stripe never records an invoice's tax twice
// (tax.StripeTaxProvider.Commit). A commit that fails waits before its next
// try (deferTaxWork).
//
// The scheduler runs it every tick. It returns how many it recorded, and an
// error for each that failed.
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
		// Stop when the run is ending. This is not an error, and the next tick
		// lists the rest again.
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

// rowBudget limits the work on one invoice of a run: one call to Stripe Tax,
// at most 92 s, and its write.
const rowBudget = 5 * time.Minute

// rowContext is the context for one invoice of a scheduled run. It is limited
// by rowBudget, and has one time for all of the invoice's work.
func (s *Service) rowContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return run.Limit(clock.EnsureEffectiveNow(ctx, s.clock), rowBudget)
}

// deferTaxWork sets when to try again after a failed commit or reversal. It
// uses the real clock, because the lists compare with the database's now().
// When the write fails, it is logged, and the invoice is tried at the next
// run. When ctx has ended it writes nothing, because the invoice itself did
// not fail.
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

// RetryPendingTaxReversal reverses the tax of voided invoices whose reversal
// failed (reverseInvoiceTax). One that fails again waits before its next try
// (deferTaxWork).
//
// The scheduler runs it every tick. It returns how many it reversed, and an
// error for each that failed.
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
