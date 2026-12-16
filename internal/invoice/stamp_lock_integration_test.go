package invoice_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// A charge's stamp (StampPendingConfirm) locks the invoice row FOR NO KEY
// UPDATE and writes the charge's attempt row under that lock. It does not
// wait for a transaction that holds the row FOR KEY SHARE, as the
// foreign-key check of an insert that references the invoice does. The test
// holds the row FOR KEY SHARE, starts the stamp, and fails if the stamp is
// seen waiting for the holder.
//
// Mutation-verify: lock the invoice row FOR UPDATE before the attempt row is
// written → the stamp waits for the holder, and the test fails.
func TestStampPendingConfirm_DoesNotWaitForAKeyShareHolder(t *testing.T) {
	r := newLockRig(t)
	id := r.h.seedPayable(t, r.ctx, r.h.custID, 5000, 1)
	hold, err := r.h.invStore.ClaimManualCollect(r.ctx, r.h.tenantID, id)
	if err != nil || !hold.Held() {
		t.Fatalf("claim: held=%v err=%v", hold.Held(), err)
	}
	inv, err := r.h.invStore.Get(r.ctx, r.h.tenantID, id)
	if err != nil {
		t.Fatalf("read the invoice: %v", err)
	}

	_, holderPID := r.holdInvoiceRow(t, id, "FOR KEY SHARE")
	const pi = "pi_key_share_holder"
	var applied bool
	stamp := start(r.ctx, func(ctx context.Context) error {
		var err error
		_, applied, err = r.h.invStore.StampPendingConfirm(ctx, r.h.tenantID, domain.InvoiceChargeAttempt{
			InvoiceID: id, StripePaymentIntentID: pi, Trigger: domain.ChargeTriggerChargeNow,
			Outcome: domain.ChargeAttemptPending, AmountCents: 5000, OccurredAt: time.Now().UTC(),
		}, hold, inv.ChargeAttemptSeq)
		return err
	})
	if pid := r.blockedBy(t, holderPID, stamp.done); pid != 0 {
		t.Fatalf("the stamp (backend %d) waits for the transaction holding the invoice row FOR KEY SHARE", pid)
	}
	if stamp.err != nil || !applied {
		t.Fatalf("stamp: applied=%v err=%v", applied, stamp.err)
	}

	got, err := r.h.invStore.Get(r.ctx, r.h.tenantID, id)
	if err != nil {
		t.Fatalf("read the invoice: %v", err)
	}
	if got.PaymentStatus != domain.PaymentUnknown || got.StripePaymentIntentID != pi {
		t.Errorf("invoice is %s on %q, want unknown on %q", got.PaymentStatus, got.StripePaymentIntentID, pi)
	}
	var outcome string
	if err := r.admin.QueryRowContext(r.ctx,
		`SELECT outcome FROM invoice_charge_attempts WHERE invoice_id = $1 AND stripe_payment_intent_id = $2`,
		id, pi).Scan(&outcome); err != nil {
		t.Fatalf("read the attempt row: %v", err)
	}
	if outcome != string(domain.ChargeAttemptPending) {
		t.Errorf("attempt row is %s, want pending", outcome)
	}
}
