package billing_test

import (
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
)

// The operator cancels while the last period's unpaid invoice (4900c) has a
// dunning run waiting on its next retry, 72 hours away. The invoice stays
// finalized and owed in full, nothing is voided or credited, and the run goes
// on as scheduled: active, its attempt count and next retry unchanged.
func TestCancel_UnpaidInvoiceWithARetryRun_StaysOwedAndTheRunGoesOn(t *testing.T) {
	// Three retries, so the rig's run, at one attempt, is not due for days.
	r := newDunningRig(t, "cancel keeps the unpaid invoice", domain.DunningPolicy{
		Enabled: true, RetryDays: []int{3, 3, 3},
		FinalSubscriptionAction: domain.SubActionNone, FinalInvoiceAction: domain.InvActionMarkUncollectible,
	})
	before, err := r.dstore.GetRun(r.ctx, r.tenantID, r.runID())
	if err != nil {
		t.Fatalf("read run: %v", err)
	}
	canceled, err := r.subSvc.Cancel(r.ctx, r.tenantID, r.sub.ID)
	if err != nil || canceled.Status != domain.SubscriptionCanceled {
		t.Fatalf("cancel: %v status=%s, want canceled", err, canceled.Status)
	}

	inv := r.invoice(r.unpaid.ID)
	if inv.Status != domain.InvoiceFinalized || inv.PaymentStatus == domain.PaymentSucceeded ||
		inv.TotalAmountCents != lastPeriodCents || inv.AmountDueCents != lastPeriodCents {
		t.Errorf("invoice status=%s payment=%s total=%dc amount_due=%dc, want finalized, unpaid, %dc owed in full",
			inv.Status, inv.PaymentStatus, inv.TotalAmountCents, inv.AmountDueCents, lastPeriodCents)
	}
	if notes := creditNotesOn(t, r.ctx, r.db, r.tenantID, inv.ID); len(notes) != 0 {
		t.Errorf("%d credit notes on the invoice, want none", len(notes))
	}
	if len(r.stopper.stopped) != 0 {
		t.Errorf("StopCollection calls = %v, want none: nothing was voided", r.stopper.stopped)
	}
	run, err := r.dstore.GetRun(r.ctx, r.tenantID, r.runID())
	if err != nil {
		t.Fatalf("read run: %v", err)
	}
	if run.State != domain.DunningActive || run.AttemptCount != before.AttemptCount ||
		run.NextActionAt == nil || before.NextActionAt == nil || !run.NextActionAt.Equal(*before.NextActionAt) {
		t.Errorf("run state=%s attempts=%d next=%v, want active at %d attempts with its next retry still %v",
			run.State, run.AttemptCount, run.NextActionAt, before.AttemptCount, before.NextActionAt)
	}
}
