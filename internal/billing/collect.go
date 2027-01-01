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

// collectBudget is the time collecting one invoice may take: credit, the card
// charge and saving its result, or the email.
const collectBudget = 5 * time.Minute

// CollectInvoice collects an invoice right after it was finalized, so it does
// not wait for the next auto-charge sweep. It does what the sweep does for one
// invoice (collectOne). Errors are only logged: finalizing put the invoice in
// the sweep's queue, so a later run finishes what fails here.
//
// asOf is when credit is applied, and when the invoice counts as paid if
// nothing is left due. A period close passes its period's end. nil means the
// time on ctx. Credit bought after asOf is used too; asOf only decides which
// grants had expired, and for the invoice of a period or a cancel that is its
// issued_at instead (domain.DrawsCreditAsOfIssue).
//
// It does nothing for an invoice that is not finalized.
//
// It keeps running when ctx is canceled. Otherwise a client that hangs up
// could stop a charge after it was sent and before its result is saved.
func (e *Engine) CollectInvoice(ctx context.Context, tenantID, invoiceID string, asOf *time.Time) {
	ctx, cancel := run.Detach(ctx, collectBudget)
	defer cancel()
	inv, err := e.invoices.Get(ctx, tenantID, invoiceID)
	if err != nil {
		slog.WarnContext(ctx, "collect: invoice reload failed; the auto-charge sweep will collect it",
			"invoice_id", invoiceID, "error", err)
		return
	}
	if inv.Status != domain.InvoiceFinalized {
		return
	}
	_, err = e.collectOne(ctx, inv, asOf)
	switch {
	case err == nil:
	case refusedClaim(err):
		slog.DebugContext(ctx, "collect: another charge has the invoice", "invoice_id", invoiceID, "error", err)
	default:
		slog.WarnContext(ctx, "collect: did not complete; "+collectFailureNext(err),
			"invoice_id", invoiceID, "error", err)
	}
}

// collectFailureNext says, for the log, what happens to an invoice that
// CollectInvoice did not finish. The sweep tries again only while the invoice
// is in its queue. A refused charge took it out. So did an answer that was
// unclear, or a payment that could not be saved: the invoice is then
// "unknown", which the sweep never takes.
func collectFailureNext(err error) string {
	var notMade *notCollectedError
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
