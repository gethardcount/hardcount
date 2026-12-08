package billing_test

import (
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
)

// The operator cancels while the last period's invoice (4900c) is unpaid. The
// invoice stays finalized and owed in full, and nothing is voided or credited.
func TestCancel_UnpaidInvoice_StaysOwed(t *testing.T) {
	r := newUnpaidRig(t, "cancel keeps the unpaid invoice")
	_, err := r.subSvc.EndPlan(r.ctx, r.tenantID, r.sub.CustomerID)
	canceled, getErr := r.subStore.Get(r.ctx, r.tenantID, r.sub.ID)
	if err != nil || getErr != nil || canceled.Status != domain.SubscriptionCanceled {
		t.Fatalf("cancel: %v (read %v) status=%s, want canceled", err, getErr, canceled.Status)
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
}
