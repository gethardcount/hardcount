package billing

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/payment"
	"github.com/gethardcount/hardcount/internal/platform/run"
)

// collectBudget bounds one collect: credits, the charge (chargeLimit) and the
// settle or decline after it, or the invoice email of a usage invoice or a
// customer with no card.
const collectBudget = 5 * time.Minute

// CollectInvoice collects one just-finalized invoice now, in the caller's
// request or tick, instead of waiting for the next auto-charge sweep.
//
// It is a nudge, not a second collector. The finalize write already queued
// the invoice (auto_charge_pending is set in the same statement that makes it
// finalized), and this runs the sweep's own processAutoCharge on that one row,
// which takes the invoice's charge hold as the sweep does. So a crash before
// or during this call loses nothing: the sweep finds the flag on its next
// tick and finishes the job. Errors are logged, never returned, for the same
// reason.
//
// at is the instant credits are applied at, and the paid_at of an invoice
// settled with nothing owed (born at $0, or brought to $0 by credits or a
// credit note). A period close passes its period's end, so paid_at lands
// there. A nil at uses the instant bound on ctx (a request's, or a job's
// row's). The credit ledger's entry is dated when it is written, whatever at
// is.
//
// The draw tests only each grant's expiry, so credit bought after at is
// drawn too. A period close's invoice and a cancel's final invoice test
// expiry at their issued_at (the period end, or the cancel), however late
// they are collected; any other invoice tests it at at
// (domain.DrawsCreditAsOfIssue).
//
// A draft (an operator's, or a usage draft an earlier release left) is not
// collected: the call returns at once for an invoice that is not finalized,
// and taking the charge hold (ClaimAutoCharge) requires status=finalized
// too.
//
// Collection is not abortable by the caller's cancellation. Request-time
// callers would otherwise abort the Stripe call at its most ambiguous moment
// on a client disconnect, along with the charger's 'unknown' outcome write.
// The collect has collectBudget, and the charge in it chargeLimit.
func (e *Engine) CollectInvoice(ctx context.Context, tenantID, invoiceID string, at *time.Time) {
	if e.charger == nil || e.paymentSetups == nil {
		return
	}
	ctx, cancel := run.Detach(ctx, collectBudget)
	defer cancel()
	inv, err := e.invoices.GetInvoice(ctx, tenantID, invoiceID)
	if err != nil {
		slog.WarnContext(ctx, "collect: invoice reload failed; the auto-charge sweep will collect it",
			"invoice_id", invoiceID, "error", err)
		return
	}
	if inv.Status != domain.InvoiceFinalized {
		return
	}
	_, err = e.processAutoCharge(ctx, inv, at)
	switch {
	case err == nil:
	case refusedClaim(err):
		slog.DebugContext(ctx, "collect: another charge has the invoice", "invoice_id", invoiceID, "error", err)
	default:
		slog.WarnContext(ctx, "collect: did not complete; "+collectFailureNext(err),
			"invoice_id", invoiceID, "error", err)
	}
}

// collectFailureNext says what happens next to an invoice the finalize-time
// collect did not finish. "The auto-charge sweep will retry" is true only
// while the invoice is still queued: a definite refusal took it out of the
// queue (ClaimAutoCharge needs payment_status 'pending', and chargeCard
// cleared the flag), and an unclear answer, or a payment whose settle failed,
// left it 'unknown'. Saying it for those sent the reader to a sweep that would never touch the invoice
// (min-charge check 2026-10-22, finding 4.2).
func collectFailureNext(err error) string {
	var notMade *chargeNotMade
	var pe *payment.PaymentError
	var unsaved *payment.ChargedNotSavedError
	switch {
	case errors.As(err, &unsaved):
		return "Stripe took the payment and it could not be saved in time: the invoice is unknown, and its webhook or the next payment check marks it paid"
	case errors.As(err, &notMade):
		return notMade.OperatorSafeMessage()
	case errors.As(err, &pe) && !pe.Unknown:
		return "Stripe refused the charge, so the invoice is marked failed and out of the auto-charge queue; it waits for Collect payment, a payment or a void"
	case errors.As(err, &pe):
		return "Stripe's answer was unclear, so Hardcount asks Stripe what happened before anything charges the invoice again"
	default:
		return "the invoice is still queued, and the auto-charge sweep will retry"
	}
}
