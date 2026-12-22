package payment_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/email"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// Stripe can report one payment as failed and as succeeded: a card declined,
// then accepted, on the same PaymentIntent. When the reports arrive at the same
// time, in either order, the invoice ends paid once, with no failure showing
// (#989).
//
// Each round holds the invoice's row while a success, its redelivery and a
// failure queue for it, so all three have read the invoice as unpaid. Only what
// each re-reads under the row lock can then keep the payment single.
//
// It fails when one of these is removed:
//   - payInvoice's row lock: the second success books 0 as paid;
//   - its already-paid return: the second success raises a false notice;
//   - MarkPaymentFailedReportingTransition's row lock, or MovesInvoice's paid
//     case: the failure marks the paid invoice failed.
func TestSucceededAndFailed_AtOnce_PaidOnce(t *testing.T) {
	const rounds = 10 // per kind of invoice and order
	r := newTopupRig(t, "succeeded-failed-race")
	ordinary := func(t *testing.T) domain.Invoice {
		inv, err := r.invSvc.Create(r.ctx, r.tenantID, invoice.CreateInput{
			CustomerID: r.custID, Currency: "USD",
			LineItems: []invoice.AddLineItemInput{{Description: "Consulting", Quantity: 1, UnitAmountCents: topupPrice}},
		})
		if err == nil {
			inv, err = r.invSvc.Finalize(r.ctx, r.tenantID, inv.ID)
		}
		if err != nil {
			t.Fatalf("create invoice: %v", err)
		}
		return inv
	}

	for _, kind := range []struct {
		name   string
		create func(*testing.T) domain.Invoice
		grants int
		// A top-up's customer owes nothing, so a decline emails nobody.
		declineEmails int
	}{{"invoice", ordinary, 0, 1}, {"topup", r.create, 1, 0}} {
		for _, failedFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/failed first %t", kind.name, failedFirst), func(t *testing.T) {
				for round := range rounds {
					inv := kind.create(t)
					pi := "pi_" + inv.ID
					r.waitingOn(t, inv, pi)

					succeeded := func() error { return r.pay(t, inv.ID, "evt_ok_"+pi, pi, topupPrice) }
					failed := func() error {
						return r.stripe.HandleWebhook(r.ctx, r.tenantID, domain.StripeWebhookEvent{
							StripeEventID: "evt_failed_" + pi, EventType: "payment_intent.payment_failed", ObjectType: "payment_intent",
							InvoiceID: inv.ID, PaymentIntentID: pi, PaymentStatus: "requires_payment_method", FailureMessage: "Your card was declined.",
							Payload: map[string]any{}, ReceivedAt: time.Now().UTC(), OccurredAt: time.Now().UTC(),
						})
					}
					reports, failures := []func() error{succeeded, failed, succeeded}, 0
					if failedFirst {
						reports, failures = []func() error{failed, succeeded, succeeded}, 1
					}
					r.queueOnRow(t, inv.ID, reports)

					got, err := r.invSvc.Get(r.ctx, r.tenantID, inv.ID)
					if err != nil {
						t.Fatal(err)
					}
					if got.Status != domain.InvoicePaid || got.PaymentStatus != domain.PaymentSucceeded || got.StripePaymentIntentID != pi ||
						got.AmountPaidCents != topupPrice || got.AmountDueCents != 0 {
						t.Fatalf("round %d: %s/%s by %q, paid %d, due %d; want paid once in full by %s", round,
							got.Status, got.PaymentStatus, got.StripePaymentIntentID, got.AmountPaidCents, got.AmountDueCents, pi)
					}
					if got.LastPaymentError != "" || got.Attention != nil {
						t.Errorf("round %d: the paid invoice shows a failure: error %q, notice %+v", round, got.LastPaymentError, got.Attention)
					}
					if g := r.grants(t, inv.ID); len(g) != kind.grants {
						t.Errorf("round %d: %d credit grants, want %d", round, len(g), kind.grants)
					}
					// A failure recorded before the success was true when it was
					// recorded, so its event and email stay. After the success it
					// sends nothing.
					for event, want := range map[string]int{
						domain.EventInvoicePaid: 1, domain.EventPaymentSucceeded: 1, domain.EventPaymentFailed: failures,
						domain.EventPaymentDuplicateCharge: 0, domain.EventPaymentReceivedOnVoidedInvoice: 0,
					} {
						if n := r.count(t, `SELECT count(*) FROM webhook_outbox WHERE event_type = $1 AND payload->'invoice'->>'id' = $2`, event, inv.ID); n != want {
							t.Errorf("round %d: %d %s events, want %d", round, n, event, want)
						}
					}
					for kindOfEmail, want := range map[string]int{
						email.TypePaymentReceipt: 1, email.TypePaymentFailed: failures * kind.declineEmails,
					} {
						if n := r.count(t, `SELECT count(*) FROM email_outbox WHERE email_type = $1 AND payload->>'public_token' = $2`, kindOfEmail, inv.PublicToken); n != want {
							t.Errorf("round %d: %d %s emails, want %d", round, n, kindOfEmail, want)
						}
					}
					if n := r.count(t, `SELECT count(*) FROM invoice_charge_attempts WHERE invoice_id = $1 AND outcome = 'succeeded'`, inv.ID); n != 1 {
						t.Errorf("round %d: %d payment attempts read succeeded, want 1", round, n)
					}
				}
			})
		}
	}
}

// waitingOn charges the invoice with a charge whose confirm gets no answer, so
// the invoice waits, as unknown, on the PaymentIntent pi.
func (r *topupRig) waitingOn(t *testing.T, inv domain.Invoice, pi string) {
	t.Helper()
	r.client.mu.Lock()
	r.client.id, r.client.noAnswer = pi, true
	r.client.mu.Unlock()
	if _, err := r.charge(t, inv); err == nil {
		t.Fatal("a charge with no answer returned no error")
	}
	if got := r.get(t, inv.ID); got.PaymentStatus != domain.PaymentUnknown || got.StripePaymentIntentID != pi {
		t.Fatalf("setup: payment %s on %q, want unknown on %s", got.PaymentStatus, got.StripePaymentIntentID, pi)
	}
}

// queueOnRow holds the invoice's row, starts each report once the one before
// it waits for that row, then lets go. Postgres gives the row to the first
// waiter, and the others follow.
func (r *topupRig) queueOnRow(t *testing.T, invoiceID string, reports []func() error) {
	t.Helper()
	holder, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(holder)
	if _, err := holder.ExecContext(r.ctx, `SELECT 1 FROM invoices WHERE id = $1 FOR UPDATE`, invoiceID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, len(reports))
	for i, report := range reports {
		go func() { done <- report() }()
		deadline := time.Now().Add(10 * time.Second)
		for r.count(t, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) <= i {
			if time.Now().After(deadline) {
				t.Fatalf("report %d never waited for the invoice's row", i)
			}
			time.Sleep(time.Millisecond)
		}
	}
	postgres.Rollback(holder)
	for range reports {
		if err := <-done; err != nil {
			t.Errorf("a report failed: %v", err)
		}
	}
}
