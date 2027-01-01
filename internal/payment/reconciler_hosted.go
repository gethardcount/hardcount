package payment

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/platform/scheduler"
)

// HostedSessionLedger keeps the claims of payment pages. *CheckoutSessionStore
// implements it.
type HostedSessionLedger interface {
	ListHostedToReconcile(ctx context.Context, checkedBefore time.Time, limit int) ([]CheckoutClaim, error)
	MarkSessionCompleted(ctx context.Context, tenantID, claimID string) error
	MarkExpired(ctx context.Context, tenantID, claimID string) error
	TouchReconcile(ctx context.Context, tenantID, claimID string) error
}

// CheckoutSessionReader reads what became of a Checkout session at Stripe.
// *LiveStripeClient implements it.
type CheckoutSessionReader interface {
	GetCheckoutSession(ctx context.Context, sessionID string) (CheckoutSessionResult, error)
}

// CheckoutSessionResult is the part of a Stripe Checkout Session the sweep
// acts on.
type CheckoutSessionResult struct {
	Status          string // open | complete | expired
	PaymentStatus   string // paid | unpaid | no_payment_required
	PaymentIntentID string
	CustomerID      string // the Stripe customer the session saved the card to
}

// CheckoutCardRecorder saves the card a customer used on a payment page.
// *Stripe implements it, and the checkout.session.completed webhook uses the
// same method.
type CheckoutCardRecorder interface {
	RecordCheckoutCard(ctx context.Context, tenantID, customerID, stripeCustomerID, purpose string) error
}

// hostedSweepGrace is how long to leave a session alone, since it was created,
// filled or last looked at, before asking Stripe about it. The webhook usually
// records the payment within that time.
const hostedSweepGrace = 5 * time.Minute

// SetHostedSessions sets what the check of payment pages needs. Without it
// that check does nothing.
func (r *Reconciler) SetHostedSessions(ledger HostedSessionLedger, reader CheckoutSessionReader, cards CheckoutCardRecorder) {
	r.hostedLedger = ledger
	r.hostedReader = reader
	r.hostedCards = cards
}

// sweepHostedSessions asks Stripe what became of each payment page whose
// result is not known. It finds the payment whose webhook was lost. Until it
// is recorded such a payment is not on the invoice, so sweepUnknown cannot
// find it, and the invoice would stay unpaid.
//
//   - Paid: it records the payment, and then the card (ADR-021). If the
//     invoice was paid another way meanwhile, this is a second payment, and
//     the operator gets an event to refund it.
//   - Expired: it records that. Nothing was paid.
//   - Anything else, or an error: it moves the session to the back of the
//     queue. So does a check that panics (guardRow).
//
// It calls SettleSucceeded and not r.settle, which skips an invoice that is
// paid already, and would hide exactly that second payment.
func (r *Reconciler) sweepHostedSessions(ctx context.Context, limit int, panics *scheduler.Panics) (int, []error) {
	if r.hostedLedger == nil || r.hostedReader == nil {
		return 0, nil
	}
	rows, err := r.hostedLedger.ListHostedToReconcile(ctx, r.now().Add(-hostedSweepGrace), limit)
	if err != nil {
		return 0, []error{fmt.Errorf("list hosted sessions: %w", err)}
	}
	var errs []error
	resolved := 0
	for _, c := range rows {
		if ctx.Err() != nil {
			return resolved, errs // see sweep
		}
		// After a panic done is false and err nil, so the session goes to the
		// back of the queue below.
		var (
			done bool
			err  error
		)
		rowCtx, cancel := rowContext(ctx)
		guardRow(panics, func() { done, err = r.reconcileHostedSession(rowCtx, c) },
			"step", "hosted_session", "claim_id", c.ID, "invoice_id", c.InvoiceID, "tenant_id", c.TenantID)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("checkout session %s: %w", c.ID, err))
		}
		if done {
			resolved++
			continue
		}
		touchCtx, cancelTouch := run.Record(ctx)
		tErr := r.hostedLedger.TouchReconcile(touchCtx, c.TenantID, c.ID)
		cancelTouch()
		if tErr != nil {
			slog.WarnContext(ctx, "reconcile: could not rotate hosted session",
				"claim_id", c.ID, "error", tErr)
		}
	}
	return resolved, errs
}

func (r *Reconciler) reconcileHostedSession(ctx context.Context, c CheckoutClaim) (bool, error) {
	ctx = auth.WithTenantID(ctx, c.TenantID)

	sess, err := r.hostedReader.GetCheckoutSession(ctx, c.StripeSessionID)
	if err != nil {
		return false, fmt.Errorf("get checkout session: %w", err)
	}
	switch sess.Status {
	case "expired":
		if err := r.hostedLedger.MarkExpired(ctx, c.TenantID, c.ID); err != nil {
			return false, fmt.Errorf("mark expired: %w", err)
		}
		return true, nil
	case "complete":
		if sess.PaymentStatus != "paid" || sess.PaymentIntentID == "" {
			// The page takes only cards, so a finished session is paid. Leave
			// anything else for a person.
			slog.WarnContext(ctx, "reconcile: hosted session complete but not paid",
				"claim_id", c.ID, "stripe_session_id", c.StripeSessionID,
				"payment_status", sess.PaymentStatus)
			return false, nil
		}
		pi, err := r.client.GetPaymentIntent(ctx, sess.PaymentIntentID)
		if err != nil {
			return false, fmt.Errorf("get payment intent %s: %w", sess.PaymentIntentID, err)
		}
		inv, err := r.invoices.Get(ctx, c.TenantID, c.InvoiceID)
		if err != nil {
			return false, fmt.Errorf("get invoice %s: %w", c.InvoiceID, err)
		}
		// Settling a payment the webhook already recorded changes nothing, and
		// one it already flagged sends no second event (RecordPaymentAnomaly).
		if err := r.settler.SettleSucceeded(ctx, c.TenantID, inv, pi.ID, pi.AmountReceivedCents, SourceReconciler); err != nil {
			return false, fmt.Errorf("settle hosted payment: %w", err)
		}
		// Save the card before marking the session. If it fails, the next run
		// tries again, and recording the payment again changes nothing.
		if r.hostedCards != nil && sess.CustomerID != "" {
			if err := r.hostedCards.RecordCheckoutCard(ctx, c.TenantID, inv.CustomerID, sess.CustomerID, PurposeHostedInvoicePay); err != nil {
				return false, fmt.Errorf("record the session's card: %w", err)
			}
		}
		if err := r.hostedLedger.MarkSessionCompleted(ctx, c.TenantID, c.ID); err != nil {
			// The payment is recorded. The next run reads this session again,
			// which changes nothing.
			return true, fmt.Errorf("mark completed: %w", err)
		}
		return true, nil
	default:
		return false, nil
	}
}
