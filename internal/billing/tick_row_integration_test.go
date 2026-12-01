package billing_test

import (
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// endsIn runs f and fails the test if it is still running after ten seconds.
func endsIn(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("still running after 10s, want each row ended at its limit")
	}
}

// A period whose close waits for a lock ends at its limit. It counts as a
// failed attempt, as any timeout does, and the run bills the next subscription.
// Once the lock is gone and its wait has passed, it is billed.
func TestRunCycle_LockedPeriod_IsCountedAndTheNextIsBilled(t *testing.T) {
	env := newBillFailureEnv(t, "Tick Row Locked")
	stuck := env.dueSub(t, "sub-stuck", env.planOK, env.periodEnd.Add(-time.Hour))
	stuckCust := env.custID
	other, err := customer.NewPostgresStore(env.db).Create(env.ctx, env.tenantID, domain.Customer{ExternalID: "cus_next", DisplayName: "Next"})
	if err != nil {
		t.Fatalf("customer: %v", err)
	}
	env.custID = other.ID
	next := env.dueSub(t, "sub-next", env.planOK, env.periodEnd)
	// The invoice's foreign key takes the customer's row.
	release := testutil.HoldLock(t, env.admin, `SELECT 1 FROM customers WHERE id = $1 FOR UPDATE`, stuckCust)

	endsIn(t, func() { billing.RunCycleWithin(env.engine, env.ctx, 500*time.Millisecond) })
	if n := env.invoiceCount(t, next.ID); n != 1 {
		t.Errorf("the next subscription has %d invoices, want 1", n)
	}
	got := env.get(t, stuck.ID)
	if got.BillingFailure == nil || got.BillingFailure.Attempts != 1 || env.invoiceCount(t, stuck.ID) != 0 {
		t.Fatalf("the locked period: failure %+v, %d invoices; want one counted failure and no invoice", got.BillingFailure, env.invoiceCount(t, stuck.ID))
	}

	release()
	env.clock.Advance(16 * time.Minute)
	env.engine.RunCycle(env.ctx, 50, nil)
	if n := env.invoiceCount(t, stuck.ID); n != 1 {
		t.Errorf("after the lock is gone: %d invoices, want 1", n)
	}
}

// A queued invoice whose row stays locked ends at its limit, and the sweep works
// the next one, here an invoice that owes nothing and is marked paid. The next
// sweep charges the first.
func TestRetryPendingCharges_LockedInvoice_TheNextIsWorked(t *testing.T) {
	h := newCollectHarness(t)
	stuck, next := h.seed(t, "INV-TICK-1"), h.seedOwing(t, "INV-TICK-2", 0)
	charger := &countingCharger{store: h.invoices}
	e := h.newEng(testPaymentSetupsReady{}, charger, nil)
	release := testutil.HoldLock(t, testutil.AdminPool(t), `SELECT 1 FROM invoices WHERE id = $1 FOR UPDATE`, stuck.ID)

	endsIn(t, func() { billing.RetryPendingChargesWithin(e, h.ctx, 500*time.Millisecond) })
	if got, err := h.invoices.Get(h.ctx, h.tenantID, next.ID); err != nil || got.Status != domain.InvoicePaid || charger.count(stuck.ID) != 0 {
		t.Fatalf("the next invoice is %s, %v, and the locked one was charged %d times; want paid and 0", got.Status, err, charger.count(stuck.ID))
	}

	release()
	e.RetryPendingCharges(h.ctx, 50, nil)
	if got := charger.count(stuck.ID); got != 1 {
		t.Errorf("charges after the lock is gone: %d, want 1", got)
	}
}
