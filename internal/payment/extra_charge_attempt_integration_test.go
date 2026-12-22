package payment

import (
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// On Stripe's payment page a second card can pay after the first is declined,
// on one PaymentIntent. If the invoice was withdrawn or paid another way
// meanwhile, the money is flagged for a refund, and the attempt row must say
// Stripe took it, not that the card was declined. A decline reported late and the
// hosted sweep's own report change nothing and send no second event.
func TestExtraCharge_AfterADeclineOnTheSamePayment(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		close      func(r *chargeRig, inv domain.Invoice) error
	}{
		{"voided invoice", domain.EventPaymentReceivedOnVoidedInvoice, func(r *chargeRig, inv domain.Invoice) error {
			_, err := r.invSvc.Void(r.ctx, r.tenantID, inv.ID)
			return err
		}},
		{"paid outside Stripe", domain.EventPaymentDuplicateCharge, func(r *chargeRig, inv domain.Invoice) error {
			_, err := r.invSvc.RecordOfflinePayment(r.ctx, r.tenantID, inv.ID, "wire")
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const pi = "pi_page"
			r := newChargeRig(t, "Extra Charge "+tc.name)
			inv := r.seed("INV-EXTRA")
			declined := func() {
				t.Helper()
				if err := r.stripe.SettleFailed(r.ctx, r.tenantID, r.get(inv.ID), PaymentFailure{
					PaymentIntentID: pi, Purpose: PurposeHostedInvoicePay, Message: "Your card was declined.", DeclineCode: "generic_decline",
				}, SourceWebhook); err != nil {
					t.Fatalf("decline: %v", err)
				}
			}
			check := func(when string) {
				t.Helper()
				a := r.attemptsOf(inv.ID)
				if len(a) != 1 || a[0].Outcome != domain.ChargeAttemptSucceeded || a[0].AmountCents != rigDue {
					t.Errorf("%s: attempts %+v, want one, succeeded, %d", when, a, rigDue)
				}
				if got := r.get(inv.ID); got.PaymentAnomalyKind != tc.kind || got.PaymentAnomalyPaymentIntentID != pi {
					t.Errorf("%s: anomaly %q on %q, want %s on %s", when, got.PaymentAnomalyKind, got.PaymentAnomalyPaymentIntentID, tc.kind, pi)
				}
				if n := r.events(tc.kind, inv.ID); n != 1 {
					t.Errorf("%s: %s events = %d, want 1", when, tc.kind, n)
				}
			}

			declined()
			if err := tc.close(r, inv); err != nil {
				t.Fatalf("close the invoice: %v", err)
			}
			r.lateWebhook("payment_intent.succeeded", inv.ID, pi)
			check("the payment")
			declined()
			check("a decline reported late")

			r.fake.pis = append(r.fake.pis, &fakePI{id: pi, status: "succeeded", amount: rigDue})
			ledger := &fakeHostedLedger{rows: []CheckoutClaim{{ID: "cks_1", TenantID: r.tenantID, InvoiceID: inv.ID, StripeSessionID: "cs_1", Status: "invoice_settled"}}}
			r.rec.SetHostedSessions(ledger, fakeSessionReader{"cs_1": {Status: "complete", PaymentStatus: "paid", PaymentIntentID: pi}}, nil)
			r.ageUpdated(inv.ID, 5*time.Minute)
			r.runClean()
			check("the hosted sweep")
			assertIDs(t, "completed", ledger.completed, "cks_1")
		})
	}
}

// A payment in another currency is flagged before it is settled. When every
// settle from the webhook failed, the hosted sweep is what still pays the
// invoice: the flag must not make it skip the settle.
func TestHostedSweep_SettlesAPaymentFlaggedForItsCurrency(t *testing.T) {
	const pi = "pi_other_currency"
	r := newChargeRig(t, "Hosted Sweep Currency")
	inv := r.seed("INV-CURRENCY")
	if _, err := r.invoices.RecordPaymentAnomaly(r.ctx, r.tenantID, inv.ID, domain.EventPaymentCurrencyMismatch, pi, rigDue,
		domain.InvoiceWebhookData(inv, map[string]any{"incoming_payment_intent_id": pi, "captured_cents": rigDue, "charge_currency": "EUR"})); err != nil {
		t.Fatalf("flag the payment: %v", err)
	}
	r.fake.pis = append(r.fake.pis, &fakePI{id: pi, status: "succeeded", amount: rigDue})
	r.rec.SetHostedSessions(&fakeHostedLedger{rows: []CheckoutClaim{{ID: "cks_1", TenantID: r.tenantID, InvoiceID: inv.ID, StripeSessionID: "cs_1", Status: "open"}}},
		fakeSessionReader{"cs_1": {Status: "complete", PaymentStatus: "paid", PaymentIntentID: pi}}, nil)
	r.runClean()
	if got := r.get(inv.ID); got.Status != domain.InvoicePaid || got.StripePaymentIntentID != pi {
		t.Errorf("invoice %s on %q, want paid by %s", got.Status, got.StripePaymentIntentID, pi)
	}
	if n := r.events(domain.EventPaymentCurrencyMismatch, inv.ID); n != 1 {
		t.Errorf("payment.currency_mismatch events = %d, want 1", n)
	}
}
