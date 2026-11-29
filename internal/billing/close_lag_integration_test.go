package billing_test

import (
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/usage"
)

// A period ends at a boundary B, and the billing run closes it on a later
// tick: up to an hour later today, longer after downtime or a failed attempt.
// These tests pin what the close bills when it runs late.
//
// They use cancelRig (cancel_after_period_end_integration_test.go): a monthly
// plan with a 5000c in_arrears base and a 1c/call sum meter, a one-month
// period [P0, P1) and 100 events × qty 10 in its first hours. Time is bound per
// call with clock.WithEffectiveNow, as the billing run binds each row's
// instant.

// makeLastMeter makes the rig's meter a last meter. Its plan prices it with
// one catch-all price: the billed quantity is the latest event's in the
// period. Written past the API, which refuses an aggregation change once the
// meter has events (ADR-130 §2): it stands for configuration made before the
// period.
func (r *cancelRig) makeLastMeter(t *testing.T) {
	t.Helper()
	tx, err := r.f.db.BeginTx(r.base, postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin bypass: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.Exec(`UPDATE meters SET aggregation = 'last' WHERE id = $1`, r.f.meterID); err != nil {
		t.Fatalf("make the meter a last meter: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func (r *cancelRig) ingestOne(t *testing.T, at time.Time, qty int64) {
	t.Helper()
	ts := at
	if _, err := r.f.usageSvc.Ingest(r.at(at.Add(time.Minute)), r.f.tenantID, usage.IngestInput{
		CustomerID: r.f.customerID, MeterID: r.f.meterID, Quantity: decimal.NewFromInt(qty), Timestamp: &ts,
	}); err != nil {
		t.Fatalf("ingest at %v: %v", at, err)
	}
}

// TestLateClose_Last_BillsValueAsOfPeriodEnd (D2): a last meter bills the
// latest value in the period. The value changes to 100 five hours after the
// boundary, and the billing run closes the period an hour after that. The
// ended period's invoice must bill 10 (the value at the boundary), not 100.
//
// Mutation seam: drop the `timestamp < $4` bound from the last-value read in
// usage/postgres.go (AggregateForBillingPeriodByAgg) → the invoice bills 100.
func TestLateClose_Last_BillsValueAsOfPeriodEnd(t *testing.T) {
	r := newCancelRig(t, "close lag last")
	r.makeLastMeter(t)
	p0, p1 := r.f.cycleStart, r.f.cycleEnd
	r.ingestOne(t, p1.Add(5*time.Hour), 100)

	if gen, failures := r.f.engine.RunCycleForTenant(r.at(p1.Add(6*time.Hour)), r.f.tenantID, 50); gen != 1 || len(failures) != 0 {
		t.Fatalf("billing run: generated=%d failures=%v, want 1 and none", gen, failures)
	}
	invs, lines := r.liveInvoices(t)
	inv := invoiceFor(t, invs, p0, p1)
	usageCents, _ := sumLines(lines[inv.ID])
	if usageCents != 10 {
		t.Errorf("ended period [P0, P1) bills last usage %dc, want 10c: the value at the period end, not the value set 5h after it", usageCents)
	}
}

// TestLateClose_Last_CatchUp_EachPeriodBillsItsOwnValue (D2, catch-up): the
// billing run is two periods behind. Each period's invoice bills the latest
// value in its own period: 10 for [P0, P1) and 40 for [P1, P2), even though
// the run reads both after the value became 70.
func TestLateClose_Last_CatchUp_EachPeriodBillsItsOwnValue(t *testing.T) {
	r := newCancelRig(t, "close lag last catch-up")
	r.makeLastMeter(t)
	p0, p1 := r.f.cycleStart, r.f.cycleEnd
	r.ingestOne(t, p1.AddDate(0, 0, 3), 40)
	p2 := p1.AddDate(0, 1, 0)
	r.ingestOne(t, p2.Add(2*time.Hour), 70)

	gen, failures := r.f.engine.RunCycleForTenant(r.at(p2.Add(3*time.Hour)), r.f.tenantID, 50)
	if gen != 2 || len(failures) != 0 {
		t.Fatalf("billing run: generated=%d failures=%v, want 2 and none", gen, failures)
	}
	invs, lines := r.liveInvoices(t)
	first := invoiceFor(t, invs, p0, p1)
	sub := r.sub(t)
	second := invoiceFor(t, invs, p1, *sub.CurrentBillingPeriodStart)
	if u, _ := sumLines(lines[first.ID]); u != 10 {
		t.Errorf("[P0, P1) bills last usage %dc, want 10c", u)
	}
	if u, _ := sumLines(lines[second.ID]); u != 40 {
		t.Errorf("[P1, P2) bills last usage %dc, want 40c", u)
	}
}

// wantWriteRefusedUnbilled: a subscription write was refused because a period
// ended and could not be billed.
func wantWriteRefusedUnbilled(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("the write succeeded with an ended period still unbilled; want it refused with unbilled_period")
	}
	if !errors.Is(err, errs.ErrInvalidState) || errs.Code(err) != "unbilled_period" {
		t.Fatalf("write error = %v (code %q), want an invalid-state error with code unbilled_period", err, errs.Code(err))
	}
}

// TestCloseLag_WriteWhileBillingFails_Refused: P0 ended and its close keeps
// failing. A write in the gap must not act on the ended period: it is refused
// with unbilled_period, the same answer an immediate cancel gives, and changes
// nothing. Once billing works, the same write lands in the new period.
//
// Mutation seam: make CloseEndedPeriodFirst return the row without the
// still-due check → the schedule is written onto the ended period and the
// next close cancels at P1.
func TestCloseLag_WriteWhileBillingFails_Refused(t *testing.T) {
	r := newCancelRig(t, "close lag write refused")
	p0, p1 := r.f.cycleStart, r.f.cycleEnd
	r.f.invAdapter.createTxErr = errors.New("invoice insert refused (test)")
	now := p1.Add(time.Hour)

	_, err := r.f.subSvc.ScheduleCancel(r.at(now), r.f.tenantID, r.f.subID)
	wantWriteRefusedUnbilled(t, err)
	_, _, err = r.f.subSvc.ClearScheduledCancel(r.at(now), r.f.tenantID, r.f.subID)
	wantWriteRefusedUnbilled(t, err)
	sub := r.sub(t)
	if sub.CancelAtPeriodEnd || !sub.CurrentBillingPeriodStart.Equal(p0) {
		t.Fatalf("after the refusals: cancel_at_period_end=%v period start=%v, want nothing written and the period still [P0, P1)",
			sub.CancelAtPeriodEnd, sub.CurrentBillingPeriodStart)
	}
	if sub.BillingFailure == nil || sub.BillingFailure.Attempts != 1 {
		t.Fatalf("billing failure = %+v, want the first refused write's attempt saved (attempt 1); the second write ran inside the wait and attempted nothing", sub.BillingFailure)
	}

	// Billing works again; retry-billing closes P0, and the schedule lands in P1.
	r.f.invAdapter.createTxErr = nil
	now = now.Add(time.Hour)
	if res, err := r.f.subSvc.RetryBilling(r.at(now), r.f.tenantID, r.f.subID); err != nil || res.InvoicesGenerated != 1 {
		t.Fatalf("retry billing: %v generated=%d", err, res.InvoicesGenerated)
	}
	scheduled, err := r.f.subSvc.ScheduleCancel(r.at(now), r.f.tenantID, r.f.subID)
	if err != nil || !scheduled.CancelAtPeriodEnd || !scheduled.CurrentBillingPeriodStart.Equal(p1) {
		t.Fatalf("schedule after the retry: %v cancel_at_period_end=%v period start=%v, want scheduled in [P1, P2)", err, scheduled.CancelAtPeriodEnd, scheduled.CurrentBillingPeriodStart)
	}
	r.runWritesNothing(t, now.Add(time.Hour))
	if s := r.sub(t); s.Status != domain.SubscriptionActive {
		t.Errorf("status = %s, want active until the end of [P1, P2)", s.Status)
	}
}

// TestCloseLag_PlanChange_OnEndedPeriod_RefusedInTx (D3 backstop): the plan
// change finds, under the subscription row lock, a period that ended
// unbilled (a boundary that passed after the handler's pre-close; here the
// service is called with no pre-close at all). It must refuse with
// unbilled_period and schedule nothing, not schedule for the end of a period
// the billing run has not closed.
func TestCloseLag_PlanChange_OnEndedPeriod_RefusedInTx(t *testing.T) {
	r := newCancelRig(t, "close lag plan change backstop")
	p0, p1 := r.f.cycleStart, r.f.cycleEnd
	next, _, err := r.f.pricingSvc.CreatePlan(r.base, r.f.tenantID, pricing.CreatePlanInput{
		Code: "pln_next", Name: "Next", Currency: "USD", BillingInterval: domain.BillingMonthly,
		BaseAmountCents: 6000, BaseBillTiming: domain.BillInArrears, Prices: []pricing.PriceInput{{MeterID: r.f.meterID, PriceShape: perUnitShape("1")}},
	})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	r.f.subSvc.SetPlanReader(r.f.pricingSvc)

	_, err = r.f.subSvc.SchedulePlanChange(r.at(p1.Add(2*time.Hour)), r.f.tenantID, r.f.subID, r.f.itemID,
		subscription.PlanChangeInput{NewPlanID: next.ID})
	wantWriteRefusedUnbilled(t, err)
	if sub := r.sub(t); !sub.CurrentBillingPeriodStart.Equal(p0) || sub.Items[0].PlanID != r.f.planID || sub.Items[0].PendingPlanID != "" {
		t.Fatalf("after the refusal: period start=%v plan=%s pending=%q, want [P0, P1) on the first plan with nothing scheduled",
			sub.CurrentBillingPeriodStart, sub.Items[0].PlanID, sub.Items[0].PendingPlanID)
	}
}
