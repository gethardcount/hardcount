package payment_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/payment"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// A top-up can be paid for 60 days after it was made (domain.TopupPayWindow).
// After that no payment starts on it and none is recorded; a payment that
// started earlier still settles.

// madeAgo moves the top-up's created_at to the interval before now.
func (r *topupRig) madeAgo(t *testing.T, invID, interval string) {
	t.Helper()
	r.exec(t, `UPDATE invoices SET created_at = now() - $2::interval WHERE id = $1`, invID, interval)
}

func (r *topupRig) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	tx, err := r.db.BeginTx(r.ctx, postgres.TxBypass, "")
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(r.ctx, q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// On day 61 each start refuses, and nothing is charged or recorded. The
// charger's own check is reached by a claim taken on day 59.
func TestTopup_PastItsPayWindow_NoPaymentStarts(t *testing.T) {
	r := newTopupRig(t, "Topup Pay Window Starts")
	inv := r.create(t)
	sessions := payment.NewCheckoutSessionStore(r.db)

	r.madeAgo(t, inv.ID, "59 days")
	hold, err := r.invStore.ClaimManualCollect(r.ctx, r.tenantID, inv.ID)
	if err != nil || !hold.Held() {
		t.Fatalf("Collect's claim on day 59: %v, held %v; want held", err, hold.Held())
	}
	r.madeAgo(t, inv.ID, "61 days")
	if _, err := r.stripe.ChargeInvoiceNow(r.ctx, r.tenantID, r.get(t, inv.ID), hold, "cus_stripe_topup", "pm_topup"); errs.Code(err) != domain.TopupTooOldCode {
		t.Errorf("charge on day 61 = %v, want topup_too_old", err)
	}
	if len(r.client.params) != 0 {
		t.Errorf("%d PaymentIntents created, want none", len(r.client.params))
	}
	// The charger frees the hold of a charge it never sent, so the claim
	// below is refused on the top-up's age alone.
	if n := r.count(t, `SELECT count(*) FROM invoices WHERE id = $1 AND auto_charge_claimed_until IS NULL`, inv.ID); n != 1 {
		t.Fatal("the refused charge left its hold set")
	}

	if hold, err := r.invStore.ClaimManualCollect(r.ctx, r.tenantID, inv.ID); err != nil || hold.Held() {
		t.Errorf("Collect's claim on day 61: %v, held %v; want refused", err, hold.Held())
	}
	if _, _, err := sessions.ClaimOpenAudited(r.ctx, r.tenantID, inv.ID, inv.AmountDueCents, "USD", false, nil); errs.Code(err) != domain.TopupTooOldCode {
		t.Errorf("hosted claim on day 61 = %v, want topup_too_old", err)
	}
	if _, err := r.invSvc.RecordOfflinePayment(r.ctx, r.tenantID, inv.ID, "Wire"); errs.Code(err) != domain.TopupTooOldCode {
		t.Errorf("record on day 61 = %v, want topup_too_old", err)
	}
	if got := r.get(t, inv.ID); !got.UnpaidTopup() || len(r.grants(t, inv.ID)) != 0 {
		t.Errorf("status %s, %d grants; want an unpaid top-up and no grant", got.Status, len(r.grants(t, inv.ID)))
	}
}

// paidSession answers that every Checkout session was paid.
type paidSession struct{}

func (paidSession) GetCheckoutSession(context.Context, string) (payment.CheckoutSessionResult, error) {
	return payment.CheckoutSessionResult{Status: "complete", PaymentStatus: "paid", PaymentIntentID: "pi_day59"}, nil
}

// A payment started on the hosted page on day 59 settles on day 61: by the
// webhook, or, when the webhook was lost after checkout.session.completed,
// by the hosted reconcile. The top-up is issued and its credit granted.
func TestTopup_PaymentStartedOnDay59_SettlesOnDay61(t *testing.T) {
	for _, by := range []string{"webhook", "hosted reconcile"} {
		t.Run(by, func(t *testing.T) {
			r := newTopupRig(t, "Topup Pay Window Settle "+by)
			inv := r.create(t)
			sessions := payment.NewCheckoutSessionStore(r.db)

			r.madeAgo(t, inv.ID, "59 days")
			claim, _, err := sessions.ClaimOpenAudited(r.ctx, r.tenantID, inv.ID, inv.AmountDueCents, "USD", false, nil)
			if err != nil {
				t.Fatalf("hosted claim on day 59: %v", err)
			}
			if _, err := sessions.FillSession(r.ctx, r.tenantID, claim.ID, "cs_day59", "https://checkout.stripe.test/cs_day59", time.Now().Add(time.Hour)); err != nil {
				t.Fatalf("fill session: %v", err)
			}
			r.madeAgo(t, inv.ID, "61 days")

			if by == "webhook" {
				if err := r.pay(t, inv.ID, "evt_day61", "pi_day59", inv.AmountDueCents); err != nil {
					t.Fatalf("webhook on day 61: %v", err)
				}
			} else {
				r.exec(t, `UPDATE checkout_sessions SET status = 'completed', updated_at = now() - interval '10 minutes' WHERE id = $1`, claim.ID)
				// Pay again meanwhile answers that a payment is in progress,
				// not that the offer expired.
				if _, _, err := sessions.ClaimOpenAudited(r.ctx, r.tenantID, inv.ID, inv.AmountDueCents, "USD", false, nil); errs.Code(err) != "payment_in_progress" {
					t.Errorf("hosted claim with the payment unrecorded = %v, want payment_in_progress", err)
				}
				rec := payment.NewReconciler(r.client, r.invStore, r.stripe, time.Second)
				rec.SetHostedSessions(sessions, paidSession{}, nil)
				if _, failed := rec.Run(r.ctx, 50); len(failed) != 0 {
					t.Fatalf("reconcile on day 61: %v", failed)
				}
			}

			got := r.get(t, inv.ID)
			if got.Status != domain.InvoicePaid || got.InvoiceNumber == "" || len(r.grants(t, inv.ID)) != 1 {
				t.Fatalf("status %s, number %q, %d grants; want paid, numbered, one grant", got.Status, got.InvoiceNumber, len(r.grants(t, inv.ID)))
			}
		})
	}
}

// The SQL rule closes at the same instant as the Go rule: 60 days after the
// top-up was made, to the microsecond.
func TestTopupPayableSQL_ClosesAtTheInstant(t *testing.T) {
	r := newTopupRig(t, "Topup Pay Window Instant")
	inv := r.get(t, r.create(t).ID)
	closes := inv.CreatedAt.Add(domain.TopupPayWindow)
	if r.count(t, `SELECT count(*) FROM invoices WHERE id = $1 AND `+domain.TopupPayableSQL("invoices", "$2"), inv.ID, closes.Add(-time.Microsecond)) != 1 {
		t.Error("not payable a microsecond before 60 days")
	}
	if r.count(t, `SELECT count(*) FROM invoices WHERE id = $1 AND `+domain.TopupPayableSQL("invoices", "$2"), inv.ID, closes) != 0 {
		t.Error("still payable at 60 days")
	}
	if inv.TopupTooOld(closes.Add(-time.Microsecond)) || !inv.TopupTooOld(closes) {
		t.Error("the Go rule closes at another instant")
	}
}
