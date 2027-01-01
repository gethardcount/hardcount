package payment

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/platform/scheduler"
)

// ReconcileInvoiceStore reads and changes the invoices whose payment has no
// known result.
type ReconcileInvoiceStore interface {
	ListUnknownPayments(ctx context.Context, olderThan time.Time, limit int) ([]domain.Invoice, error)
	// Get reads the invoice again just before its payment is recorded, because
	// a webhook may have recorded it while Stripe was asked.
	Get(ctx context.Context, tenantID, id string) (domain.Invoice, error)
	// RecordProviderSync saves the status Stripe gave and when, for a payment
	// that has not finished. It moves the invoice to the back of the queue,
	// and shows the operator how long a payment has been waiting.
	RecordProviderSync(ctx context.Context, tenantID, id, providerStatus string) error
	// EndAttemptWithoutPayment ends an attempt that took no payment: no bank
	// answered, and it is canceled at Stripe. The invoice can then be charged
	// again. The customer gets no email, and reason is saved on the attempt
	// (ADR-137).
	//
	// Do not call it for a payment that was refunded since. That one
	// succeeded, and is recorded as paid.
	EndAttemptWithoutPayment(ctx context.Context, tenantID, id, paymentIntentID, reason string) (domain.InvoicePaymentStatus, bool, error)
	// EndAttemptAfterOfflinePayment marks an open attempt as failed when it
	// took no money and the invoice was meanwhile paid outside Stripe. The
	// invoice does not change.
	EndAttemptAfterOfflinePayment(ctx context.Context, tenantID, invoiceID, paymentIntentID, reason, declineCode string) (bool, error)
}

// Settler records the result of a payment with all that follows from it: the
// invoice's state, the card, the event and the email (ADR-049). The webhook
// uses the same methods, so a payment found here has the same effects as one
// the webhook reported. *Stripe implements it.
type Settler interface {
	SettleSucceeded(ctx context.Context, tenantID string, inv domain.Invoice, paymentIntentID string, capturedCents int64, source SettlementSource) error
	SettleFailed(ctx context.Context, tenantID string, inv domain.Invoice, f PaymentFailure, source SettlementSource) error
}

// Reconciler asks Stripe what became of payments whose result is not known,
// and records it.
//
// Every charge marks its invoice PaymentUnknown before the confirm
// (StampPendingConfirm), and a clear answer moves it on. It stays unknown
// while Stripe works on the payment, or when the answer was lost in a timeout
// or a crash. The card may have been charged, so the invoice must not be
// charged again before Stripe is asked.
//
// It leaves an invoice alone until it has been unknown for olderThan, because
// the webhook usually comes first.
type Reconciler struct {
	client    StripeClient
	invoices  ReconcileInvoiceStore
	olderThan time.Duration    // the unknown sweep's cool-off
	now       func() time.Time // the cutoffs for stale rows only (when a row counts as stale); no settle writes it
	// settler records each result.
	settler Settler
	// hostedLedger and hostedReader are for the payment pages
	// (reconciler_hosted.go). Without them, as in unit tests, those are not
	// checked.
	hostedLedger HostedSessionLedger
	hostedReader CheckoutSessionReader
	hostedCards  CheckoutCardRecorder
}

// NewReconciler returns a Reconciler. An olderThan of 0 or less means 60
// seconds. settler is required.
func NewReconciler(client StripeClient, invoices ReconcileInvoiceStore, settler Settler, olderThan time.Duration) *Reconciler {
	if olderThan <= 0 {
		olderThan = 60 * time.Second
	}
	return &Reconciler{
		client:    client,
		invoices:  invoices,
		settler:   settler,
		olderThan: olderThan,
		now:       func() time.Time { return time.Now().UTC() },
	}
}

// Run asks Stripe about every invoice that is unknown for long enough, and
// then about finished payment pages (reconciler_hosted.go). It returns how
// many it settled, paid or failed, and an error for each that could not be
// checked.
//
// A row whose check panics is marked as checked (guardRow), and the rest still
// run. The first panic is raised again at the end, which alerts the operator.
// Raised at once, a row that always panics would stop all those after it on
// every run.
func (r *Reconciler) Run(ctx context.Context, limit int) (int, []error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return 0, []error{err}
	}
	var panics scheduler.Panics
	n1, errs := r.sweepUnknown(ctx, limit, &panics)
	n2, e2 := r.sweepHostedSessions(ctx, limit, &panics)
	errs = append(errs, e2...)
	if panics.Panicked() {
		// The panic drops errs, which only the caller logs. Log them here, so
		// another row's failure is not hidden while one row keeps panicking.
		for _, err := range errs {
			slog.ErrorContext(ctx, "reconciler error", "reconciler", "payment_unknown", "mode", domain.ModeName(livemode), "error", err)
		}
		panics.Repanic()
	}
	return n1 + n2, errs
}

// guardRow checks one row and reports whether that panicked. args name the row
// in the log. After a panic the caller must mark the row as checked: the lists
// give the least recently checked rows first, so it would otherwise come first
// on every run and hold up the others.
func guardRow(panics *scheduler.Panics, check func(), args ...any) (panicked bool) {
	panicked = true
	func() {
		defer panics.Guard(args...)
		check()
		panicked = false
	}()
	return panicked
}

// sweepUnknown checks the invoices that have been unknown for longer than
// olderThan, one by one, at Stripe.
func (r *Reconciler) sweepUnknown(ctx context.Context, limit int, panics *scheduler.Panics) (int, []error) {
	invoices, err := r.invoices.ListUnknownPayments(ctx, r.now().Add(-r.olderThan), limit)
	if err != nil {
		return 0, []error{fmt.Errorf("list unknown payments: %w", err)}
	}

	var (
		resolved int
		errs     []error
	)
	for _, inv := range invoices {
		if ctx.Err() != nil {
			// Shutdown or a lost lease: the rest wait for the next tick, and are
			// not stamped as checked.
			return resolved, errs
		}
		rowCtx, cancel := rowContext(ctx)
		var (
			changed bool
			err     error
		)
		panicked := guardRow(panics, func() { changed, err = r.reconcileOne(rowCtx, inv) },
			"step", "reconcile_unknown", "invoice_id", inv.ID, "tenant_id", inv.TenantID)
		cancel()
		if panicked {
			r.recordSync(ctx, inv, inv.ProviderPaymentStatus)
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("invoice %s: %w", inv.ID, err))
			continue
		}
		if changed {
			resolved++
		}
	}
	return resolved, errs
}

// rowBudget is the time one row may take: up to three calls to Stripe, 92
// seconds each at most, and saving the result. The next row then has its turn.
const rowBudget = 5 * time.Minute

// rowContext returns the ctx for one row: its time limit, and one time for all
// it writes. A payment itself is dated when Stripe's answer arrives
// (clock.AtArrival).
func rowContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return run.Limit(clock.EnsureEffectiveNow(ctx, clock.Real()), rowBudget)
}

type terminalKind int

const (
	terminalSucceeded terminalKind = iota
	terminalFailed
)

// reconcileOne asks Stripe about one invoice's payment, and records the result
// if it is final. Otherwise it leaves it for the webhook or the next run.
func (r *Reconciler) reconcileOne(ctx context.Context, inv domain.Invoice) (bool, error) {
	// Put the invoice's tenant on ctx. The tenant's Stripe keys are found by
	// it, and a background job's ctx has none.
	ctx = auth.WithTenantID(ctx, inv.TenantID)

	res, err := r.client.GetPaymentIntent(ctx, inv.StripePaymentIntentID)
	if err != nil {
		// Stripe did not say: it failed, refused the key, or does not know the
		// payment in this account. Leave the invoice and try again later.
		//
		// Mark it as checked, with the status last seen. The oldest checked
		// come first and a run takes a fixed number, so the invoices of an
		// account with a bad key would otherwise come first for ever, and no
		// newer one would be checked.
		r.recordSync(ctx, inv, inv.ProviderPaymentStatus)
		return false, fmt.Errorf("get payment intent %s: %w", inv.StripePaymentIntentID, err)
	}

	if inv.Status == domain.InvoicePaid && inv.PaidOutOfBand {
		return r.reconcileAfterOfflinePayment(ctx, inv, res)
	}

	switch res.Status {
	case "succeeded":
		// The payment succeeded, so the invoice is paid. That is so even if it
		// was refunded since: the refund has a webhook of its own (ADR-134).
		return r.settle(ctx, inv, res.ID, res.AmountReceivedCents, res.Purpose, "", terminalSucceeded, res.Status, "", "", "")

	case "canceled", "requires_payment_method":
		if res.Status == "canceled" && !answered(res) && res.Purpose != PurposeHostedInvoicePay {
			// Canceled before any bank was asked. That is no failed payment,
			// so end the attempt without an email.
			return r.endWithoutPayment(ctx, inv, res.ID, res.Status, domain.AttemptReasonNeverConfirmed)
		}
		return r.settleDeclined(ctx, inv, res)

	case "requires_confirmation", "requires_action", "requires_capture":
		// This is Hardcount's own charge, and it never finished. Either its
		// confirm did not reach Stripe, or Stripe waits for the customer or
		// for a capture, which Hardcount has no way to do. It would never end
		// by itself.
		//
		// Cancel it first, so a confirm that arrives late can take no money.
		// Then end the attempt without an email, because no bank took a
		// charge. If Stripe refuses the cancel, a confirm came first, and the
		// next run reads what it did.
		//
		// A payment on the customer's payment page is theirs to finish.
		if res.Purpose != PurposeHostedInvoicePay {
			if err := r.client.CancelPaymentIntent(ctx, res.ID); err != nil {
				// Mark it as checked, or a cancel that always fails would keep
				// this invoice first in the queue.
				r.recordSync(ctx, inv, res.Status)
				return false, fmt.Errorf("cancel unfinished payment intent %s: %w", res.ID, err)
			}
			// Read the payment again: its confirm may have arrived just before
			// the cancel, and been declined. Then record the decline, so the
			// customer is told and a stolen card is not charged again. With no
			// answer on it, no bank was asked.
			after, err := r.client.GetPaymentIntent(ctx, res.ID)
			if err != nil {
				r.recordSync(ctx, inv, "canceled")
				return false, fmt.Errorf("read payment intent %s after canceling it: %w", res.ID, err)
			}
			if answered(after) {
				return r.settleDeclined(ctx, inv, after)
			}
			return r.endWithoutPayment(ctx, inv, res.ID, "canceled", domain.AttemptReasonNeverConfirmed)
		}
		r.recordSync(ctx, inv, res.Status)
		return false, nil

	case "processing":
		// Not finished. Save what Stripe said and that we looked, so this
		// invoice goes to the back of the queue and does not hold up newer
		// ones.
		r.recordSync(ctx, inv, res.Status)
		slog.DebugContext(ctx, "reconcile: PI still in flight, recorded and skipping",
			"invoice_id", inv.ID, "stripe_payment_intent_id", res.ID, "stripe_status", res.Status)
		return false, nil

	default:
		return false, fmt.Errorf("unexpected stripe PI status %q", res.Status)
	}
}

// reconcileAfterOfflinePayment handles a charge with an unknown result on an
// invoice that the operator has since recorded as paid outside Stripe:
//
//   - it succeeded: the customer paid twice, and settle reports
//     payment.duplicate_charge;
//   - it was declined or canceled: it took nothing, and the attempt is closed;
//   - it never finished: it is canceled first, so it can take nothing later,
//     and closed;
//   - anything else: it is checked again on the next run.
//
// The invoice stays as the operator left it.
func (r *Reconciler) reconcileAfterOfflinePayment(ctx context.Context, inv domain.Invoice, res PaymentIntentResult) (bool, error) {
	reason := "reconciled: " + res.Status
	switch res.Status {
	case "succeeded":
		// Reporting the second payment also closes the attempt
		// (RecordPaymentAnomaly). If that fails, it stays open for the next
		// run.
		return r.settle(ctx, inv, res.ID, res.AmountReceivedCents, res.Purpose, "", terminalSucceeded, res.Status, "", "", "")
	case "canceled", "requires_payment_method":
	case "requires_confirmation", "requires_action", "requires_capture":
		if err := r.client.CancelPaymentIntent(ctx, res.ID); err != nil {
			r.recordSync(ctx, inv, res.Status)
			return false, fmt.Errorf("cancel unfinished payment intent %s: %w", res.ID, err)
		}
		reason = "reconciled: canceled"
	default:
		r.recordSync(ctx, inv, res.Status)
		return false, nil
	}
	ended, err := r.invoices.EndAttemptAfterOfflinePayment(ctx, inv.TenantID, inv.ID, res.ID, reason, res.DeclineCode)
	if err != nil || !ended {
		r.recordSync(ctx, inv, res.Status)
	}
	return ended, err
}

// settleDeclined records a payment that a bank was asked for and that took no
// money, as the webhook does. It passes on:
//
//   - the purpose: a decline on a payment page does not change the invoice;
//   - the decline code and the card, so Collect does not charge a card the
//     bank refused for good;
//   - Stripe's message for the card, which the customer's email shows. The
//     "reconciled:" text is for the invoice only.
func (r *Reconciler) settleDeclined(ctx context.Context, inv domain.Invoice, res PaymentIntentResult) (bool, error) {
	return r.settle(ctx, inv, res.ID, 0, res.Purpose, "reconciled: "+res.Status, terminalFailed, res.Status, res.DeclineCode, res.StripePaymentMethodID, res.CardMessage)
}

// endWithoutPayment ends an attempt that took no payment
// (EndAttemptWithoutPayment). If that fails or does not apply, it marks the
// invoice as checked, so it goes to the back of the queue.
func (r *Reconciler) endWithoutPayment(ctx context.Context, inv domain.Invoice, paymentIntentID, providerStatus, reason string) (bool, error) {
	status, applied, err := r.invoices.EndAttemptWithoutPayment(ctx, inv.TenantID, inv.ID, paymentIntentID, reason)
	if err != nil || !applied {
		r.recordSync(ctx, inv, providerStatus)
	}
	if err != nil {
		return false, fmt.Errorf("end attempt %s without a payment: %w", paymentIntentID, err)
	}
	if applied {
		slog.InfoContext(ctx, "reconcile: the charge's PaymentIntent took no payment; the invoice can be charged again",
			"invoice_id", inv.ID, "tenant_id", inv.TenantID, "stripe_payment_intent_id", paymentIntentID,
			"payment_status", string(status), "reason", reason)
	}
	return applied, nil
}

// recordSync saves the status Stripe gave and the time. An error is only
// logged: the invoice is then checked again sooner, which does no harm. It
// works after the row's time is used up (run.Record).
func (r *Reconciler) recordSync(ctx context.Context, inv domain.Invoice, providerStatus string) {
	ctx, cancel := run.Record(ctx)
	defer cancel()
	if err := r.invoices.RecordProviderSync(ctx, inv.TenantID, inv.ID, providerStatus); err != nil {
		slog.WarnContext(ctx, "reconcile: could not record provider sync",
			"invoice_id", inv.ID, "stripe_status", providerStatus, "error", err)
	}
}

// settle records a final result through the Settler, as the webhook does
// (ADR-049), unless the webhook has recorded it meanwhile.
func (r *Reconciler) settle(ctx context.Context, inv domain.Invoice, paymentIntentID string, capturedCents int64, purpose, failMsg string, kind terminalKind, providerStatus, declineCode, declinedCard, cardMessage string) (bool, error) {
	// Read the invoice again, because a webhook may have come while Stripe was
	// asked. If that fails use the copy from the list; the Settler checks
	// again.
	fresh := inv
	if got, gerr := r.invoices.Get(ctx, inv.TenantID, inv.ID); gerr == nil {
		fresh = got
	}
	// This payment is recorded already, so do nothing, or the customer could
	// get a second email. An invoice paid another way goes on: a success is
	// then a second payment to report, and a decline is ignored.
	if fresh.StripePaymentIntentID == paymentIntentID && (fresh.Status == domain.InvoicePaid ||
		fresh.PaymentStatus == domain.PaymentSucceeded ||
		fresh.PaymentStatus == domain.PaymentFailed) {
		// Mark it as checked. Usually it has left the list by now. One whose
		// invoice is paid while its payment_status is not final stays on it,
		// and would otherwise come first on every run.
		r.recordSync(ctx, inv, providerStatus)
		slog.InfoContext(ctx, "reconcile: invoice already settled by another path, skipping",
			"invoice_id", inv.ID, "payment_status", fresh.PaymentStatus, "invoice_status", fresh.Status)
		return false, nil
	}

	switch kind {
	case terminalSucceeded:
		// capturedCents is what Stripe says it received. SettleSucceeded
		// compares it with the amount due (ADR-068).
		if err := r.settler.SettleSucceeded(ctx, inv.TenantID, fresh, paymentIntentID, capturedCents, SourceReconciler); err != nil {
			r.recordSync(ctx, inv, providerStatus) // so a settle that keeps failing rotates
			return false, fmt.Errorf("settle succeeded: %w", err)
		}
	default:
		if err := r.settler.SettleFailed(ctx, inv.TenantID, fresh, PaymentFailure{
			PaymentIntentID: paymentIntentID, Message: failMsg, Purpose: purpose,
			DeclineCode: declineCode, StripePaymentMethodID: declinedCard, CardMessage: cardMessage,
		}, SourceReconciler); err != nil {
			r.recordSync(ctx, inv, providerStatus)
			return false, fmt.Errorf("settle failed: %w", err)
		}
	}
	return true, nil
}

// answered reports whether a bank or Stripe gave an answer about the payment:
// there is a charge, or a payment error. A charge alone does not decide it. A
// payment the customer must confirm is refused with an error and no charge,
// and the customer must be told.
func answered(res PaymentIntentResult) bool {
	return res.Charged || res.DeclineCode != "" || res.CardMessage != ""
}
