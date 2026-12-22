package invoice_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// An operator's Collect payment that ends with no payment, on an invoice only
// the operator charges, leaves it failed: Home lists it, and the automatic
// charge does not take it. Only the operator charges an invoice a bank
// declined before, or one out of the automatic charge's queue. A queued
// invoice no bank declined goes back to pending instead
// (TestSettle_FreesTheChargeHoldOfTheAttemptItEnds).
func TestEndAttemptWithoutPayment_LeavesFailedWhatOnlyTheOperatorCharges(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "End Attempt Failed")
	store := invoice.NewPostgresStore(db)

	// stamp records a charge outcome at the invoice's current counter.
	stamp := func(t *testing.T, id string, status domain.InvoicePaymentStatus, pi, msg string) {
		t.Helper()
		inv, err := store.Get(ctx, tenantID, id)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if _, applied, err := store.StampChargeOutcome(ctx, tenantID, id, inv.ChargeAttemptSeq, status, pi, msg); err != nil || !applied {
			t.Fatalf("stamp %s on %q: applied=%v err=%v", status, pi, applied, err)
		}
	}
	setUnknown := func(t *testing.T, id string) {
		t.Helper()
		tx, err := db.BeginTx(ctx, postgres.TxBypass, "")
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer postgres.Rollback(tx)
		if _, err := tx.ExecContext(ctx, `UPDATE invoices SET payment_status = 'unknown' WHERE id = $1`, id); err != nil {
			t.Fatalf("set unknown: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
	}

	for _, tc := range []struct {
		name, num string
		fail      func(t *testing.T, id string, hold domain.ChargeHold) // ends the first charge
	}{
		{"a bank declined it", "INV-EAF-DECLINED", func(t *testing.T, id string, _ domain.ChargeHold) {
			stamp(t, id, domain.PaymentProcessing, "pi_first", "")
			_, res, err := store.MarkPaymentFailedReportingTransition(ctx, tenantID, id,
				domain.PaymentFailureReport{PaymentIntentID: "pi_first", Message: "Your card has insufficient funds.", DeclineCode: "insufficient_funds"}, nil)
			if err != nil || !res.Recorded {
				t.Fatalf("decline: recorded=%v err=%v", res.Recorded, err)
			}
		}},
		{"a bank declined it, and an earlier release left it queued", "INV-EAF-OLDQUEUE", func(t *testing.T, id string, _ domain.ChargeHold) {
			stamp(t, id, domain.PaymentProcessing, "pi_first", "")
			if _, _, err := store.MarkPaymentFailedReportingTransition(ctx, tenantID, id,
				domain.PaymentFailureReport{PaymentIntentID: "pi_first", Message: "Your card has insufficient funds."}, nil); err != nil {
				t.Fatalf("decline: %v", err)
			}
			bypassExec(t, db, `UPDATE invoices SET auto_charge_pending = TRUE WHERE id = $1`, id)
		}},
		{"Stripe refused the charge outright", "INV-EAF-REFUSED", func(t *testing.T, id string, _ domain.ChargeHold) {
			stamp(t, id, domain.PaymentFailed, "", "No such customer")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv := seedClaimableInvoice(t, db, ctx, tenantID, tc.num)
			hold, err := store.ClaimAutoCollect(ctx, tenantID, inv.ID)
			if err != nil || !hold.Held() {
				t.Fatalf("first claim: held=%v err=%v", hold.Held(), err)
			}
			tc.fail(t, inv.ID, hold)

			// Collect payment gets no answer, and the reconciler finds its
			// PaymentIntent took no payment.
			if hold, err := store.ClaimManualCollect(ctx, tenantID, inv.ID); err != nil || !hold.Held() {
				t.Fatalf("collect claim: held=%v err=%v", hold.Held(), err)
			}
			stamp(t, inv.ID, domain.PaymentProcessing, "pi_collect", "")
			setUnknown(t, inv.ID)
			status, ended, err := store.EndAttemptWithoutPayment(ctx, tenantID, inv.ID, "pi_collect", domain.AttemptReasonNeverConfirmed)
			if err != nil || !ended || status != domain.PaymentFailed {
				t.Fatalf("end the attempt: status %q ended %v err %v, want failed, ended", status, ended, err)
			}
			if got, err := store.Get(ctx, tenantID, inv.ID); err != nil || got.AutoChargePending {
				t.Errorf("the failed invoice is still queued for the automatic charge (err %v)", err)
			}
			if hold, err := store.ClaimAutoCollect(ctx, tenantID, inv.ID); err != nil || hold.Held() {
				t.Errorf("the automatic charge claimed it: held=%v err=%v", hold.Held(), err)
			}
		})
	}
}

// Once the reconciler ends an attempt whose PaymentIntent took no payment,
// that attempt's charger can no longer write its outcome. A charger that
// stalled in its confirm still holds the counter its stamp returned. Its late
// "processing" on the canceled PaymentIntent, or its failure with no
// PaymentIntent, would put the ended invoice back in flight, or over the next
// charge's attempt.
func TestEndAttemptWithoutPayment_RefusesTheEndedAttemptsLateWrite(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "End Attempt Late Write")
	store := invoice.NewPostgresStore(db)

	for _, tc := range []struct {
		name, num string
		status    domain.InvoicePaymentStatus
		pi        string
	}{
		{"processing on its PaymentIntent", "INV-EAF-LATE-PROCESSING", domain.PaymentProcessing, "pi_A"},
		{"a failure with no PaymentIntent", "INV-EAF-LATE-FAILED", domain.PaymentFailed, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv := seedClaimableInvoice(t, db, ctx, tenantID, tc.num)
			hold, err := store.ClaimAutoCollect(ctx, tenantID, inv.ID)
			if err != nil || !hold.Held() {
				t.Fatalf("claim: held=%v err=%v", hold.Held(), err)
			}
			stamped, ok, err := store.StampPendingConfirm(ctx, tenantID, domain.InvoiceChargeAttempt{
				InvoiceID: inv.ID, StripePaymentIntentID: "pi_A", Trigger: domain.ChargeTriggerAutoCharge,
				Outcome: domain.ChargeAttemptPending, AmountCents: inv.AmountDueCents, OccurredAt: time.Now().UTC(),
			}, hold, inv.ChargeAttemptSeq)
			if err != nil || !ok {
				t.Fatalf("stamp: ok=%v err=%v", ok, err)
			}
			if _, ended, err := store.EndAttemptWithoutPayment(ctx, tenantID, inv.ID, "pi_A", domain.AttemptReasonNeverConfirmed); err != nil || !ended {
				t.Fatalf("end the attempt: ended=%v err=%v", ended, err)
			}

			got, applied, err := store.StampChargeOutcome(ctx, tenantID, inv.ID, stamped.ChargeAttemptSeq, tc.status, tc.pi, "late")
			if err != nil {
				t.Fatalf("late write: %v", err)
			}
			if applied || got.PaymentStatus != domain.PaymentPending {
				t.Errorf("the ended attempt's late %s applied=%v, invoice %s; want refused, invoice pending", tc.status, applied, got.PaymentStatus)
			}
		})
	}
}
