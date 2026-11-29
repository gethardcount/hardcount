package subscription

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// custLockAt is the instant of every write in the customer-rules lock tests:
// inside the fixture period [lockOrderPS, lockOrderPE).
var custLockAt = lockOrderPS.Add(9 * 24 * time.Hour)

// TestCustomerLock_MeterWritersSerialize: a plan change that puts a meter on
// one of a customer's subscriptions and a create of another subscription on
// the same meter, at the same moment, never both commit. Usage is summed per
// customer and meter, so two live items on one meter bill its usage twice
// every period; a plan a change schedules counts as billing the meter.
//
// The test holds the item's row, so the plan change stops at its write,
// after it took its locks and ran its checks. The racer is a create on
// another plan that bills the same meter. Neither sees the other's
// uncommitted item in its meter check unless something orders them: the
// customer-rules lock, which the plan change takes in LockForItemChangeTx and
// the create takes before its insert. The create then waits, reads the
// committed change and is refused.
//
// Mutation-verify: drop the lock from LockForItemChangeTx, or from createInTx
// → the test ends with two live items on the meter.
func TestCustomerLock_MeterWritersSerialize(t *testing.T) {
	r := newLockOrderRig(t)
	svc := NewService(r.store, clock.NewFake(custLockAt))
	svc.SetPlanReader(r.pricing)
	svc.SetPlanMeterReader(r.pricing)
	ctx := clock.WithEffectiveNow(r.ctx, custLockAt)

	const meterID = "mtr_custlock"
	plan := func(code string, meters ...string) domain.Plan {
		return createPlanPricing(t, r.db, r.ctx, r.tenantID, domain.Plan{
			Code: code, Name: code, Currency: "USD",
			BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInArrears,
			BaseAmountCents: 1000, Status: domain.PlanActive,
		}, meters...)
	}
	base := plan("custlock-base")
	p := plan("custlock-p", meterID)
	q := plan("custlock-q", meterID)
	first := r.sub(t, "custlock-first", domain.SubscriptionActive, base)

	// The test's hold on the item row: the plan change takes the
	// subscription row and the customer-rules lock, runs its checks and then
	// waits here to write the item.
	hold, err := r.admin.BeginTx(r.ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	released := false
	release := func() {
		if !released {
			released = true
			_ = hold.Rollback()
		}
	}
	defer release()
	if _, err := hold.ExecContext(r.ctx, `SELECT 1 FROM subscription_items WHERE id = $1 FOR UPDATE`, first.Items[0].ID); err != nil {
		t.Fatalf("hold the item row: %v", err)
	}

	writeDone := make(chan error, 1)
	go func() {
		_, err := svc.SchedulePlanChange(ctx, r.tenantID, first.ID, first.Items[0].ID, PlanChangeInput{NewPlanID: p.ID})
		writeDone <- err
	}()
	testutil.WaitForLockWaiter(t, r.ctx, r.admin, "subscription_items")

	racerDone := make(chan struct{})
	var racerErr error
	go func() {
		defer close(racerDone)
		_, racerErr = r.store.Create(ctx, r.tenantID, domain.Subscription{
			Code: "custlock-racer", DisplayName: "custlock-racer", CustomerID: r.custID,
			Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
			StartedAt:                 &lockOrderPS,
			CurrentBillingPeriodStart: &lockOrderPS,
			CurrentBillingPeriodEnd:   &lockOrderPE,
			NextBillingAt:             &lockOrderPE,
			Items:                     []domain.SubscriptionItem{{PlanID: q.ID, Quantity: 1}},
		})
	}()
	// The create waits for the customer-rules lock the plan change holds,
	// or, with nothing ordering them, commits at once.
	testutil.WaitForLockWaitersOrDone(t, r.ctx, r.admin, "pg_advisory_xact_lock", 1, racerDone)
	release()

	var writeErr error
	select {
	case writeErr = <-writeDone:
	case <-time.After(20 * time.Second):
		t.Fatal("the plan change never committed")
	}
	select {
	case <-racerDone:
	case <-time.After(20 * time.Second):
		t.Fatal("the create never finished")
	}

	if n := liveItemsOnMeter(t, r, meterID); n != 1 {
		t.Fatalf("%d live items bill meter %s for the customer, want 1: the plan change (err=%v) and the create (err=%v) both passed the meter check, so its usage is billed %d times", n, meterID, writeErr, racerErr, n)
	}
	if writeErr != nil {
		t.Fatalf("the plan change, which held the lock first: %v", writeErr)
	}
	if !errors.Is(racerErr, errs.ErrInvalidState) || !strings.Contains(racerErr.Error(), meterID) {
		t.Fatalf("the create = %v, want InvalidState naming meter %s", racerErr, meterID)
	}
}

// liveItemsOnMeter counts the customer's live subscription items whose plan
// or pending plan bills meterID: the claims the meter check counts.
func liveItemsOnMeter(t *testing.T, r *lockOrderRig, meterID string) int {
	t.Helper()
	var n int
	if err := r.admin.QueryRowContext(context.Background(), `
		SELECT count(DISTINCT i.id) FROM subscription_items i
		JOIN subscriptions s ON s.id = i.subscription_id
		JOIN plan_prices pp ON pp.plan_id = i.plan_id OR pp.plan_id = i.pending_plan_id
		WHERE s.customer_id = $1 AND s.status = 'active'
		  AND i.deleted_at IS NULL AND pp.meter_id = $2`, r.custID, meterID).Scan(&n); err != nil {
		t.Fatalf("count items on meter %s: %v", meterID, err)
	}
	return n
}
