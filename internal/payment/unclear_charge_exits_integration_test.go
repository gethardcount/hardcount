package payment

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// An invoice whose charge has no answer from Stripe (unknown) can be voided
// or paid outside Stripe once the charge's hold has ended (ADR-137): the
// exits for a charge Stripe can never be asked about, or a customer who paid
// another way. Neither settles a payment Stripe reports afterwards. A late
// success is flagged for the operator to refund, and a late decline leaves
// the invoice as the operator left it, with no email to the customer.

// lateWebhook delivers Stripe's report of the charge, as its webhook does.
func (r *chargeRig) lateWebhook(eventType, invoiceID, piID string) {
	r.t.Helper()
	amt := rigDue
	ev := domain.StripeWebhookEvent{
		StripeEventID: "evt_" + eventType + "_" + piID, EventType: eventType, ObjectType: "payment_intent",
		InvoiceID: invoiceID, PaymentIntentID: piID, AmountCents: &amt, Currency: "usd", Payload: map[string]any{},
		ReceivedAt: time.Now().UTC(), OccurredAt: time.Now().UTC(),
	}
	if eventType == "payment_intent.payment_failed" {
		ev.FailureMessage = "Your card was declined."
	}
	if err := r.stripe.HandleWebhook(r.ctx, r.tenantID, ev); err != nil {
		r.t.Fatalf("%s webhook: %v", eventType, err)
	}
}

// voidUnclear charges inv and leaves the charge unclear in the state status
// at Stripe, lets its hold end, and voids the invoice.
func (r *chargeRig) voidUnclear(inv domain.Invoice, status string) fakePI {
	r.t.Helper()
	pi := r.crashAfterCharge(inv, autoCharge, status)
	r.ageHold(inv.ID, endedHoldAge)
	if _, err := r.invSvc.Void(r.ctx, r.tenantID, inv.ID); err != nil {
		r.t.Fatalf("void of an unclear charge whose hold has ended: %v", err)
	}
	r.ageUpdated(inv.ID, 5*time.Minute)
	return pi
}

func TestUnclearCharge_Voided_StripeAnswersLater(t *testing.T) {
	t.Run("the payment succeeded: flagged once, still voided, read no more", func(t *testing.T) {
		r := newChargeRig(t, "Exit Void Succeeded")
		inv := r.seed("INV-EXIT-VOID-OK")
		pi := r.voidUnclear(inv, "succeeded")
		r.runClean()
		r.lateWebhook("payment_intent.succeeded", inv.ID, pi.id)

		got := r.get(inv.ID)
		if got.Status != domain.InvoiceVoided || got.PaymentAnomalyKind != domain.EventPaymentReceivedOnVoidedInvoice || got.PaymentAnomalyPaymentIntentID != pi.id {
			t.Fatalf("invoice %s, anomaly %q on %q; want voided, flagged %s on %q",
				got.Status, got.PaymentAnomalyKind, got.PaymentAnomalyPaymentIntentID, domain.EventPaymentReceivedOnVoidedInvoice, pi.id)
		}
		if n := r.events(domain.EventPaymentReceivedOnVoidedInvoice, inv.ID); n != 1 {
			t.Errorf("payment.received_on_voided_invoice rows = %d, want 1 (the sweep, then the webhook, report one charge)", n)
		}
		if n := r.events(domain.EventPaymentSucceeded, inv.ID) + r.receipts(); n != 0 {
			t.Errorf("payment.succeeded rows and receipts = %d, want 0: a voided invoice is never paid", n)
		}

		// Its outcome is known, so the unknown sweep stops asking Stripe.
		reads := r.fake.readCount()
		r.ageUpdated(inv.ID, 5*time.Minute)
		r.exec(`UPDATE invoices SET provider_synced_at = NULL WHERE id = $1`, inv.ID)
		r.runClean()
		if n := r.fake.readCount() - reads; n != 0 {
			t.Errorf("Stripe reads after the charge was flagged = %d, want 0", n)
		}
	})

	t.Run("the card was declined: still voided, no email", func(t *testing.T) {
		r := newChargeRig(t, "Exit Void Declined")
		inv := r.seed("INV-EXIT-VOID-DECLINE")
		r.voidUnclear(inv, "requires_payment_method")
		r.runClean()
		got := r.get(inv.ID)
		if got.Status != domain.InvoiceVoided || got.PaymentStatus != domain.PaymentFailed || got.PaymentAnomalyKind != "" {
			t.Fatalf("invoice %s/%s, anomaly %q; want voided/failed with no anomaly", got.Status, got.PaymentStatus, got.PaymentAnomalyKind)
		}
		if n := r.paymentFailedEmails(); n != 0 {
			t.Errorf("payment-failed emails = %d, want 0: the invoice is voided", n)
		}
	})

	t.Run("the confirm never reached Stripe: canceled, back to pending", func(t *testing.T) {
		r := newChargeRig(t, "Exit Void Never Sent")
		inv := r.seed("INV-EXIT-VOID-NEVER")
		r.fake.queueConfirm(fakeMode{kind: fakeConfirmNeverArrived})
		if _, err := r.chargeAs(r.ctx, autoCharge, inv.ID, "pm_card_1"); err == nil {
			t.Fatal("want the unclear error")
		}
		pi := r.fake.onlyPI()
		r.ageHold(inv.ID, endedHoldAge)
		if _, err := r.invSvc.Void(r.ctx, r.tenantID, inv.ID); err != nil {
			t.Fatalf("void: %v", err)
		}
		r.ageUpdated(inv.ID, 5*time.Minute)
		r.runClean()
		if st := r.fake.pi(pi.id).status; st != "canceled" {
			t.Errorf("the PaymentIntent is %s at Stripe, want canceled", st)
		}
		got := r.get(inv.ID)
		if got.Status != domain.InvoiceVoided || got.PaymentStatus != domain.PaymentPending {
			t.Fatalf("invoice %s/%s, want voided/pending, as any voided invoice: the sweep would read it forever", got.Status, got.PaymentStatus)
		}
		if a := r.attemptsOf(inv.ID); len(a) != 1 || a[0].Outcome != domain.ChargeAttemptFailed {
			t.Errorf("attempt rows = %+v, want the one attempt closed", a)
		}
	})
}

// failingGet is the invoice store with a re-read of one invoice that fails, as
// on a dropped database connection.
type failingGet struct {
	ReconcileInvoiceStore
	id string
}

func (f failingGet) Get(ctx context.Context, tenantID, id string) (domain.Invoice, error) {
	if id == f.id {
		return domain.Invoice{}, errors.New("read invoice: connection reset by peer")
	}
	return f.ReconcileInvoiceStore.Get(ctx, tenantID, id)
}

// After a recorded payment the invoice is paid and no longer names the
// PaymentIntent. The unknown sweep reads the charge through its open attempt
// until Stripe answers, so a late success is flagged with or without Stripe's
// webhook, and a late decline leaves the invoice as the operator left it.
func TestUnclearCharge_PaymentRecorded_StripeAnswersLater(t *testing.T) {
	record := func(r *chargeRig, inv domain.Invoice) {
		if _, err := r.invSvc.RecordOfflinePayment(r.ctx, r.tenantID, inv.ID, "wire"); err != nil {
			r.t.Errorf("record a payment on an unclear charge whose hold has ended: %v", err)
		}
	}
	unclear := func(r *chargeRig, inv domain.Invoice, status string) fakePI {
		pi := r.crashAfterCharge(inv, autoCharge, status)
		r.ageHold(inv.ID, endedHoldAge)
		return pi
	}
	recorded := func(r *chargeRig, inv domain.Invoice, status string) fakePI {
		pi := unclear(r, inv, status)
		record(r, inv)
		r.ageUpdated(inv.ID, 5*time.Minute)
		return pi
	}
	flaggedOnce := func(t *testing.T, r *chargeRig, inv domain.Invoice) {
		t.Helper()
		got := r.get(inv.ID)
		if got.Status != domain.InvoicePaid || !got.PaidOutOfBand || got.AmountPaidCents != rigDue || got.PaymentAnomalyKind != domain.EventPaymentDuplicateCharge {
			t.Fatalf("invoice %s, out of band %v, paid %d, anomaly %q; want paid out of band, %d, flagged %s",
				got.Status, got.PaidOutOfBand, got.AmountPaidCents, got.PaymentAnomalyKind, rigDue, domain.EventPaymentDuplicateCharge)
		}
		if n := r.events(domain.EventPaymentDuplicateCharge, inv.ID); n != 1 {
			t.Errorf("payment.duplicate_charge rows = %d, want 1", n)
		}
		if n := r.events(domain.EventPaymentSucceeded, inv.ID) + r.receipts(); n != 0 {
			t.Errorf("payment.succeeded rows and receipts = %d, want 0", n)
		}
	}
	attemptOf := func(t *testing.T, r *chargeRig, inv domain.Invoice, pi string) domain.ChargeAttemptOutcome {
		t.Helper()
		for _, a := range r.attemptsOf(inv.ID) {
			if a.StripePaymentIntentID == pi {
				return a.Outcome
			}
		}
		t.Fatalf("no attempt on %s", pi)
		return ""
	}
	attemptIs := func(t *testing.T, r *chargeRig, inv domain.Invoice, pi string, want domain.ChargeAttemptOutcome) {
		t.Helper()
		if got := attemptOf(t, r, inv, pi); got != want {
			t.Errorf("attempt on %s is %s, want %s", pi, got, want)
		}
	}
	attemptOpen := func(t *testing.T, r *chargeRig, inv domain.Invoice, pi string) {
		t.Helper()
		if got := attemptOf(t, r, inv, pi); got != domain.ChargeAttemptPending && got != domain.ChargeAttemptUnknown {
			t.Fatalf("attempt on %s is %s, want still open", pi, got)
		}
	}
	// sweepStopped runs the sweep again and requires it to ask Stripe nothing.
	sweepStopped := func(t *testing.T, r *chargeRig, inv domain.Invoice) {
		t.Helper()
		reads := r.fake.readCount()
		r.ageUpdated(inv.ID, 5*time.Minute)
		r.exec(`UPDATE invoices SET provider_synced_at = NULL WHERE id = $1`, inv.ID)
		r.runClean()
		if n := r.fake.readCount() - reads; n != 0 {
			t.Errorf("Stripe reads after its final answer = %d, want 0", n)
		}
	}

	t.Run("the payment succeeded, with no webhook: the sweep flags it, then stops", func(t *testing.T) {
		r := newChargeRig(t, "Exit Record Swept")
		inv := r.seed("INV-EXIT-REC-SWEPT")
		pi := recorded(r, inv, "succeeded")
		r.runClean()
		flaggedOnce(t, r, inv)
		attemptIs(t, r, inv, pi.id, domain.ChargeAttemptSucceeded)
		sweepStopped(t, r, inv)
	})

	t.Run("Stripe has no final answer yet: the sweep reads again until it has", func(t *testing.T) {
		r := newChargeRig(t, "Exit Record Processing")
		inv := r.seed("INV-EXIT-REC-PROCESSING")
		pi := recorded(r, inv, "processing")
		r.runClean()
		attemptOpen(t, r, inv, pi.id)
		r.fake.setStatus(pi.id, "succeeded")
		r.runClean()
		flaggedOnce(t, r, inv)
		sweepStopped(t, r, inv)
	})

	// Stripe answered the charge, "processing", and finished it after the
	// operator recorded the payment.
	for _, reportedBy := range []string{"webhook", "sweep"} {
		t.Run("Stripe was still processing it, then it succeeds, reported by the "+reportedBy, func(t *testing.T) {
			r := newChargeRig(t, "Exit Record Answered "+reportedBy)
			inv := r.seed("INV-EXIT-REC-ANSWERED-" + reportedBy)
			pi := r.stillProcessing(inv)
			record(r, inv)
			r.fake.setStatus(pi.id, "succeeded")
			if reportedBy == "webhook" {
				r.lateWebhook("payment_intent.succeeded", inv.ID, pi.id)
			}
			r.ageUpdated(inv.ID, 5*time.Minute)
			r.runClean()
			flaggedOnce(t, r, inv)
			sweepStopped(t, r, inv)
		})
	}

	t.Run("the invoice re-read fails: the charge stays open, and the next run flags it", func(t *testing.T) {
		r := newChargeRig(t, "Exit Record Reread")
		inv := r.seed("INV-EXIT-REC-REREAD")
		pi := recorded(r, inv, "succeeded")
		failing := NewReconciler(r.fake, failingGet{ReconcileInvoiceStore: r.invoices, id: inv.ID}, r.stripe, time.Minute)
		if _, errs := failing.Run(r.ctx, 50); len(errs) > 0 {
			t.Fatalf("reconciler: %v", errs)
		}
		attemptOpen(t, r, inv, pi.id)
		r.runClean()
		flaggedOnce(t, r, inv)
		attemptIs(t, r, inv, pi.id, domain.ChargeAttemptSucceeded)
	})

	t.Run("the payment succeeded, with its webhook: flagged once, then the sweep stops", func(t *testing.T) {
		r := newChargeRig(t, "Exit Record Succeeded")
		inv := r.seed("INV-EXIT-REC-OK")
		pi := recorded(r, inv, "succeeded")
		r.lateWebhook("payment_intent.succeeded", inv.ID, pi.id)
		r.ageUpdated(inv.ID, 5*time.Minute) // the flag moved updated_at
		r.runClean()
		flaggedOnce(t, r, inv)
		attemptIs(t, r, inv, pi.id, domain.ChargeAttemptSucceeded)
		sweepStopped(t, r, inv)
	})

	t.Run("the payment is recorded during the sweep's Stripe read, which says succeeded: flagged", func(t *testing.T) {
		r := newChargeRig(t, "Exit Record Race")
		inv := r.seed("INV-EXIT-REC-RACE")
		unclear(r, inv, "succeeded")
		r.ageUpdated(inv.ID, 5*time.Minute)
		var once sync.Once
		r.fake.afterRead = func() { once.Do(func() { record(r, inv) }) }
		r.runClean()
		r.fake.afterRead = nil
		flaggedOnce(t, r, inv)
		r.ageUpdated(inv.ID, 5*time.Minute)
		r.runClean() // closes the attempt, without a second flag
		flaggedOnce(t, r, inv)
		sweepStopped(t, r, inv)
	})

	t.Run("the card was declined: neither its webhook nor the sweep changes the invoice", func(t *testing.T) {
		r := newChargeRig(t, "Exit Record Declined")
		inv := r.seed("INV-EXIT-REC-DECLINE")
		pi := recorded(r, inv, "requires_payment_method")
		before := r.get(inv.ID)
		r.lateWebhook("payment_intent.payment_failed", inv.ID, pi.id)
		r.runClean()
		got := r.get(inv.ID)
		if got.Status != domain.InvoicePaid || got.PaymentStatus != domain.PaymentSucceeded || got.PaymentAnomalyKind != "" || !got.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("invoice %s/%s, anomaly %q, updated %v (was %v); want paid/succeeded and untouched",
				got.Status, got.PaymentStatus, got.PaymentAnomalyKind, got.UpdatedAt, before.UpdatedAt)
		}
		if n := r.paymentFailedEmails() + r.events(domain.EventPaymentFailed, inv.ID); n != 0 {
			t.Errorf("payment-failed emails and events = %d, want 0", n)
		}
		attemptIs(t, r, inv, pi.id, domain.ChargeAttemptFailed)
		sweepStopped(t, r, inv)
	})

	t.Run("the charge never finished: the sweep cancels it and changes nothing on the invoice", func(t *testing.T) {
		r := newChargeRig(t, "Exit Record Unfinished")
		inv := r.seed("INV-EXIT-REC-UNFINISHED")
		pi := recorded(r, inv, "requires_action")
		r.runClean()
		if got := r.fake.pi(pi.id).status; got != "canceled" {
			t.Fatalf("PaymentIntent %s, want canceled", got)
		}
		if got := r.get(inv.ID); got.Status != domain.InvoicePaid || got.PaymentAnomalyKind != "" {
			t.Fatalf("invoice %s, anomaly %q; want paid, none", got.Status, got.PaymentAnomalyKind)
		}
		attemptIs(t, r, inv, pi.id, domain.ChargeAttemptFailed)
		sweepStopped(t, r, inv)
	})
}
