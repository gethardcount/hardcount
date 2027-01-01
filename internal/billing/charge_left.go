package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/payment"
)

// errChargeClaimRefused means this run did not collect the invoice because
// another run was collecting it.
var errChargeClaimRefused = errors.New("another run was collecting the invoice")

// notCollectedError is an invoice this run did not collect and left for a
// later one: the card was not charged, or the credit was not applied. It wraps
// domain.ErrLeftForNextRun and the cause. Its message for the operator says
// what happened and what to do.
type notCollectedError struct {
	invoice    string // as the operator knows it: its number, else its id
	why        string // what stopped the collect, in plain words
	creditOnly bool   // a usage invoice: credit alone pays it, and no card is charged
	keyRefused bool   // Stripe refused the account's API key, or none is connected
	// held is true when an earlier charge has not finished
	// (domain.ChargeHeldByAttempt). Otherwise a later run can charge now.
	held  bool
	cause error
}

func (e *notCollectedError) OperatorSafeMessage() string {
	switch {
	case e.creditOnly:
		return fmt.Sprintf("Invoice %s was not paid: %s. A later run tries again.", e.invoice, e.why)
	case e.held && e.keyRefused:
		return fmt.Sprintf("Invoice %s: Stripe refused this account's API key while charging it, so the result of that charge is not known, and the invoice is not charged again until it is: it cannot be charged twice. Fix the key under Settings → Payments; Hardcount then reads the result on a billing run, within the hour, and a later run collects what is left.", e.invoice)
	case e.held:
		return fmt.Sprintf("Invoice %s: an earlier charge attempt has not finished, so it was not charged again: it cannot be charged twice. A later run collects what is left once that attempt has ended.", e.invoice)
	case e.keyRefused:
		return fmt.Sprintf("Invoice %s was not charged: Stripe refused this account's API key, or none is connected. Nothing was charged. Fix the key under Settings → Payments, and a later run collects it.", e.invoice)
	default:
		return fmt.Sprintf("Invoice %s was not charged: %s. Nothing was charged. A later run collects it.", e.invoice, e.why)
	}
}

func (e *notCollectedError) Error() string {
	return e.OperatorSafeMessage() + " (" + e.cause.Error() + ")"
}

func (e *notCollectedError) Unwrap() []error { return []error{domain.ErrLeftForNextRun, e.cause} }

// notCollectedFor returns the error of a run that sent no charge for inv. It
// asks the store whether a run could take the invoice's charge hold now,
// because cause alone cannot tell: whoever had the hold may have kept it.
//
//   - Nothing is left to charge, or the customer is paying on the invoice's
//     page: nil.
//   - An earlier charge has not finished: a notCollectedError with held set.
//   - The invoice can be collected: a notCollectedError.
//
// If that read fails, the error wraps cause too.
func (e *Engine) notCollectedFor(ctx context.Context, inv domain.Invoice, why string, cause error) error {
	number := inv.InvoiceNumber
	if number == "" {
		number = inv.ID
	}
	notDone := "was not charged"
	if inv.PaidFromCreditOnly() {
		notDone = "was not paid" // no card is charged for it
	}
	state, err := e.invoices.ChargeClaimStateOf(ctx, inv.TenantID, inv.ID)
	if err != nil {
		return fmt.Errorf("invoice %s %s: %s (%w), and what is left of it could not be read: %w", number, notDone, why, cause, err)
	}
	switch state {
	case domain.ChargeClaimable, domain.ChargeHeldByAttempt:
		var ke *payment.StripeKeyError
		return &notCollectedError{invoice: number, why: why, creditOnly: inv.PaidFromCreditOnly(),
			keyRefused: errors.As(cause, &ke), held: state == domain.ChargeHeldByAttempt, cause: cause}
	default:
		if !errors.Is(cause, errChargeClaimRefused) {
			slog.InfoContext(ctx, "auto-charge: not charged, and nothing is left for this run to charge",
				"invoice_id", inv.ID, "claim_state", state, "error", cause)
		}
		return nil
	}
}

// refusedClaim reports whether another run was collecting the invoice. That is
// normal when CollectInvoice and CollectQueuedInvoices meet on one invoice, so
// it is logged at Debug only.
func refusedClaim(err error) bool { return errors.Is(err, errChargeClaimRefused) }
