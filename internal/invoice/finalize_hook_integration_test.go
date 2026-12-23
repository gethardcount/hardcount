package invoice

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/gethardcount/hardcount/internal/testutil"

	"github.com/gethardcount/hardcount/internal/domain"
)

// A finalize hook that fails rolls the flip back on the real store: the
// invoice stays a draft and is not queued for a charge. The hook writes the
// finalize audit row, and a finalize without its row must not leave an
// invoice that can be charged.
func TestFinalize_HookFailureRollsTheFlipBack(t *testing.T) {
	r := newSnapRig(t, "Finalize Hook Corp")
	p := r.protoInvoice("HOOK-1", domain.InvoiceDraft, domain.BillingReasonSubscriptionCycle)
	p.IssuedAt = nil
	d, err := testutil.CreateInvoice(r.ctx, r.store, r.tenantID, p, nil)
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	_, err = r.store.Finalize(r.ctx, r.tenantID, d.ID, nil, func(*sql.Tx, domain.Invoice) error {
		return errors.New("the finalize audit row could not be written")
	})
	if err == nil {
		t.Fatal("Finalize succeeded although its hook failed")
	}
	got, err := r.store.Get(r.ctx, r.tenantID, d.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != domain.InvoiceDraft || got.AutoChargePending {
		t.Fatalf("status %s, auto_charge_pending %v: want a draft not queued for a charge", got.Status, got.AutoChargePending)
	}

}
