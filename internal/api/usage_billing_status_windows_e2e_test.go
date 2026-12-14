package api

import (
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// billing_status follows the windows the close bills a meter's usage over,
// not only the period: a window starts when the subscription's plan did, and
// an instant of a meter is billed by one plan only. Each test checks the
// answers against the invoices the close builds.

// TestBillingStatus_HeldReleaseCountsTheUnbilledMetric: rows the held-usage
// release writes with a billing_status are counted in
// hardcount_usage_unbilled_total, as every other written row is (origin
// backfill, as the release writes them).
//
// Mutation check: drop the count from Release → the counter does not move.
func TestBillingStatus_HeldReleaseCountsTheUnbilledMetric(t *testing.T) {
	r := newLagRigBare(t, 0, WithInvoiceGrace(e2eGrace))
	tokens := r.newMeter("tokens")
	plan := r.planPricing("plan_held_metric", map[string]any{"meter_id": tokens, "dimension_match": map[string]any{"model": "gpt-4o", "token_type": "input"}})
	r.newSub(plan, lagP0)
	n0 := unbilledCount(t, "no_price", string(domain.UsageOriginBackfill))
	out := r.heldRelease(lagP0.AddDate(0, 0, 3), lagP0.AddDate(0, 0, 4))
	if count(out, "no_price") != 1 {
		t.Fatalf("release answer = %v, want no_price 1", out)
	}
	if got := unbilledCount(t, "no_price", string(domain.UsageOriginBackfill)) - n0; got != 1 {
		t.Errorf("%s{reason=no_price,origin=backfill} moved by %v, want 1", unbilledMetric, got)
	}
}

// TestBillingStatus_OutsideSubscription_StaysTrueWhenAPlanStartsThatDay: an
// event answered outside_subscription at 09:00 on day D stays unbilled when
// the customer gets a plan at 15:00, and one stamped 09:30 that arrives after
// the start is answered the same: a plan bills from the instant it starts
// (ADR-012, amended 2026-12-14). Its first period still starts at midnight.
//
// Mutation check: open the billing interval at the period start
// (intervalOpen) → the 09:30 event carries no status, and the first invoice
// bills both.
func TestBillingStatus_OutsideSubscription_StaysTrueWhenAPlanStartsThatDay(t *testing.T) {
	r := newLagRigBare(t, 0)
	out := r.postLabelled("calls", "d-0900", dayAt(9, 0), dayAt(9, 5), 9, nil)
	wantStatus(t, "event before the plan starts", out, "outside_subscription")

	r.newSub(r.planA, dayAt(15, 0))
	if s := r.sub(); s.CurrentBillingPeriodStart == nil || !s.CurrentBillingPeriodStart.Equal(uwDay) {
		t.Fatalf("period start after the create = %v, want midnight of the day %v", s.CurrentBillingPeriodStart, uwDay)
	}
	out = r.postLabelled("calls", "d-0930", dayAt(9, 30), dayAt(15, 30), 4, nil)
	wantStatus(t, "event before the plan started, sent after", out, "outside_subscription")
	r.ingest(dayAt(16, 0), 3)
	cyc := r.closePeriod(uwDay)
	if got := cyc.sum("usage"); got != 3 {
		t.Errorf("first invoice usage = %dc, want 3c: from the plan's start", got)
	}
	wantUsageStarts(t, "the first invoice", cyc, dayAt(15, 0))
}

// TestBillingStatus_AfterCloseOnAPlanSwappedAwayAtTheBoundary: the
// subscription is on plan A (prices calls) in April, and an earlier release
// moved it to plan C (no meter) on May 1. April's invoice bills calls on
// plan A. An
// April event sent after that invoice is after_close: its period was
// invoiced, whatever plan the subscription is on now. It is not not_on_plan,
// which would say that adding a price to the plan bills it.
//
// Mutation check: answer an invoiced period by the current plan's meters →
// the April event is not_on_plan.
func TestBillingStatus_AfterCloseOnAPlanSwappedAwayAtTheBoundary(t *testing.T) {
	r := newLagRigWith(t, WithInvoiceGrace(e2eGrace))
	r.ingest(lagP0.AddDate(0, 0, 3), 5)
	testutil.EarlierReleasePlanChange(t, uwCtx(lagB), r.db, r.tenantID, r.subID, lagB, r.planC)
	r.run(lagB.Add(2 * time.Hour))
	if s := r.sub(); s.PlanID != r.planC {
		t.Fatalf("plan after April's close = %s, want plan C", s.PlanID)
	}

	n0 := unbilledCount(t, "after_close", "api")
	out := r.postLabelled("calls", "april-late", lagP0.AddDate(0, 0, 20), lagB.Add(3*time.Hour), 6, nil)
	wantStatus(t, "April event after April's invoice, now on a plan without the meter", out, "after_close")
	if got := unbilledCount(t, "after_close", "api") - n0; got != 1 {
		t.Errorf("%s{reason=after_close,origin=api} moved by %v, want 1", unbilledMetric, got)
	}

	invs := r.invoices()
	if got := r.cycleInvoice(invs, lagP0).sum("usage"); got != 5 {
		r.logInvoices(invs)
		t.Errorf("April usage = %dc, want 5c: plan A billed calls, not the late event", got)
	}
}
