package payment

import (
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
func (r *shRig) lateWebhook(eventType, invoiceID, piID string) {
	r.t.Helper()
	amt := shDue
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
func (r *shRig) voidUnclear(inv domain.Invoice, status string) fakePI {
	r.t.Helper()
	pi := r.crashAfterCharge(inv, autoCharge, status)
	r.ageHold(inv.ID, staleSweepAge)
	if _, err := r.invSvc.Void(r.ctx, r.tenantID, inv.ID); err != nil {
		r.t.Fatalf("void of an unclear charge whose hold has ended: %v", err)
	}
	r.ageUpdated(inv.ID, 5*time.Minute)
	return pi
}

func TestUnclearCharge_Voided_StripeAnswersLater(t *testing.T) {
	t.Run("the payment succeeded: flagged once, still voided, read no more", func(t *testing.T) {
		r := newSHRig(t, "Exit Void Succeeded")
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
		r := newSHRig(t, "Exit Void Declined")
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
		r := newSHRig(t, "Exit Void Never Sent")
		inv := r.seed("INV-EXIT-VOID-NEVER")
		r.fake.queueConfirm(fakeMode{kind: fakeConfirmNeverArrived})
		if _, err := r.chargeAs(r.ctx, autoCharge, inv.ID, "pm_card_1"); err == nil {
			t.Fatal("want the unclear error")
		}
		pi := r.fake.onlyPI()
		r.ageHold(inv.ID, staleSweepAge)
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

// After a recorded payment the invoice is paid and holds no PaymentIntent, so
// the unknown sweep no longer reads it: Stripe's webhook reports the charge.
func TestUnclearCharge_PaymentRecorded_StripeAnswersLater(t *testing.T) {
	record := func(r *shRig, inv domain.Invoice, status string) fakePI {
		pi := r.crashAfterCharge(inv, autoCharge, status)
		r.ageHold(inv.ID, staleSweepAge)
		if _, err := r.invSvc.RecordOfflinePayment(r.ctx, r.tenantID, inv.ID, "wire"); err != nil {
			t.Fatalf("record a payment on an unclear charge whose hold has ended: %v", err)
		}
		return pi
	}

	t.Run("the payment succeeded: flagged as a duplicate charge, paid once", func(t *testing.T) {
		r := newSHRig(t, "Exit Record Succeeded")
		inv := r.seed("INV-EXIT-REC-OK")
		pi := record(r, inv, "succeeded")
		r.lateWebhook("payment_intent.succeeded", inv.ID, pi.id)
		got := r.get(inv.ID)
		if got.Status != domain.InvoicePaid || !got.PaidOutOfBand || got.AmountPaidCents != shDue || got.PaymentAnomalyKind != domain.EventPaymentDuplicateCharge {
			t.Fatalf("invoice %s, out of band %v, paid %d, anomaly %q; want paid out of band, %d, flagged %s",
				got.Status, got.PaidOutOfBand, got.AmountPaidCents, got.PaymentAnomalyKind, shDue, domain.EventPaymentDuplicateCharge)
		}
		if n := r.events(domain.EventPaymentDuplicateCharge, inv.ID); n != 1 {
			t.Errorf("payment.duplicate_charge rows = %d, want 1", n)
		}
		if n := r.events(domain.EventPaymentSucceeded, inv.ID) + r.receipts(); n != 0 {
			t.Errorf("payment.succeeded rows and receipts = %d, want 0", n)
		}
	})

	t.Run("the card was declined: nothing changes", func(t *testing.T) {
		r := newSHRig(t, "Exit Record Declined")
		inv := r.seed("INV-EXIT-REC-DECLINE")
		pi := record(r, inv, "requires_payment_method")
		before := r.get(inv.ID)
		r.lateWebhook("payment_intent.payment_failed", inv.ID, pi.id)
		got := r.get(inv.ID)
		if got.Status != domain.InvoicePaid || got.PaymentStatus != domain.PaymentSucceeded || !got.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("invoice %s/%s, updated %v (was %v); want paid/succeeded and untouched", got.Status, got.PaymentStatus, got.UpdatedAt, before.UpdatedAt)
		}
		if n := r.paymentFailedEmails() + r.events(domain.EventPaymentFailed, inv.ID); n != 0 {
			t.Errorf("payment-failed emails and events = %d, want 0", n)
		}
	})
}
