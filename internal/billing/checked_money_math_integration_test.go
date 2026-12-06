package billing_test

import (
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
)

// Amounts this large (near 9.2 × 10^18 cents, about $92 quadrillion) are not
// realistic. They are tested because every invoice amount is int64 cents:
// an amount past that must be an error, never a wrapped number. On an
// invoice path the invoice is refused (nothing is written, and the close is
// retried); on a read path (preview, live balance) the read fails. Inside int64 every amount is what it was.

// closeNow ends the period just ahead of now and runs the real close.
func closeNow(t *testing.T, lf *liveFixture) (int, []billing.SubBillError) {
	t.Helper()
	newEnd := time.Now().UTC().Add(time.Second).Truncate(time.Microsecond)
	lf.exec(t, `UPDATE subscriptions SET current_billing_period_end = $1, next_billing_at = $1 WHERE tenant_id = $2`, newEnd, lf.tenantID)
	time.Sleep(time.Until(newEnd.Add(500 * time.Millisecond)))
	return lf.engine.RunCycleForTenant(lf.ctx, lf.tenantID, 50)
}

// twoHugeBuckets gives the fixture meter two pricing buckets at
// 999999999999999999 cents a unit (the largest rate a new rule may have)
// and 5 units in each: each bucket's amount, 4999999999999999995 cents, fits
// int64; the two together do not.
func twoHugeBuckets(t *testing.T, lf *liveFixture) {
	t.Helper()
	for _, m := range []string{"a", "b"} {
		createRule(t, lf, map[string]string{"model": m}, flatRule("model_"+m+"_max", "999999999999999999"))
		insertUsageAt(t, lf, lf.cycleStart.Add(time.Minute), "5", map[string]any{"model": m})
	}
}

// Each usage line fits int64 cents but their sum does not: the preview, the
// live credit balance and the cost dashboard fail rather than show a wrapped
// total, and the period close is refused.
func TestCheckedMath_UsageSumPastInt64(t *testing.T) {
	lf := newLiveFixture(t, "Checked Usage Sum", 0)
	twoHugeBuckets(t, lf)

	svc := billing.NewPreviewService(lf.engine, customer.NewPostgresStore(lf.db), lf.subStore)
	if got, err := svc.CreatePreview(lf.ctx, lf.tenantID, billing.CreatePreviewRequest{CustomerID: lf.customerID, SubscriptionID: lf.subID}); !errors.Is(err, domain.ErrAmountOverflow) {
		t.Errorf("preview err = %v (totals %+v), want ErrAmountOverflow", err, got.Totals)
	}
	end := time.Now().UTC()
	if got, err := svc.CreatePreview(lf.ctx, lf.tenantID, billing.CreatePreviewRequest{
		CustomerID: lf.customerID, SubscriptionID: lf.subID, Period: billing.CreatePreviewPeriod{From: lf.cycleStart, To: end},
	}); !errors.Is(err, domain.ErrAmountOverflow) {
		t.Errorf("window preview err = %v (totals %+v), want ErrAmountOverflow", err, got.Totals)
	}
	if got, err := lf.engine.LiveCreditBalance(lf.ctx, lf.tenantID, lf.customerID); !errors.Is(err, domain.ErrAmountOverflow) {
		t.Errorf("live balance err = %v (%+v), want ErrAmountOverflow", err, got.Balances)
	}
	if _, err := lf.dashboard.GetByToken(lf.ctx, lf.token); !errors.Is(err, domain.ErrAmountOverflow) {
		t.Errorf("cost dashboard err = %v, want ErrAmountOverflow", err)
	}

	generated, failures := closeNow(t, lf)
	if len(failures) != 1 || !errors.Is(failures[0].Err, domain.ErrAmountOverflow) {
		t.Errorf("close failures = %v, want one ErrAmountOverflow", failures)
	}
	if invs := lf.listInvoices(t, lf.ctx); generated != 0 || len(invs) != 0 {
		t.Errorf("close made %d invoices (%d listed), want none", generated, len(invs))
	}
}

// The immediate cancel adds its usage lines and skips the final invoice when
// the subtotal is 0 or less. A sum past int64 is refused instead: a wrapped,
// negative subtotal would have skipped the bill with no error.
func TestCheckedMath_CancelUsageSumPastInt64(t *testing.T) {
	lf := newLiveFixture(t, "Checked Cancel Usage Sum", 0)
	twoHugeBuckets(t, lf)
	sub, err := lf.subStore.Get(lf.ctx, lf.tenantID, lf.subID)
	if err != nil {
		t.Fatalf("get sub: %v", err)
	}
	now := time.Now().UTC()
	sub.Status, sub.CanceledAt = domain.SubscriptionCanceled, &now
	inv, err := lf.engine.BillFinalOnCancel(lf.ctx, sub)
	if !errors.Is(err, domain.ErrAmountOverflow) {
		t.Errorf("cancel err = %v (invoice %q), want ErrAmountOverflow", err, inv.ID)
	}
	if invs := lf.listInvoices(t, lf.ctx); len(invs) != 0 {
		t.Errorf("%d invoices, want none", len(invs))
	}
}
