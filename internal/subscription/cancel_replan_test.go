package subscription

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
)

// The plan end's attempts (ADR-139), with the memory store and a fake biller
// whose writer can answer ErrPeriodMoved as a change that committed while
// the cancel was priced would. The real-Postgres races are in
// internal/billing/cancel_plans_before_tx_integration_test.go.

// One moved snapshot: the cancel plans again and commits once.
//
// Mutation M6 (one attempt) → the cancel fails.
func TestEndPlan_SnapshotMovedOnce_PlansAgainAndCommits(t *testing.T) {
	svc := newPlanSvc(newMemStore(), nil)
	fb := &fakeBiller{}
	svc.SetBiller(fb)
	id := seedActiveSub(t, svc)
	fb.writeMoved = 1

	if _, err := svc.EndPlan(context.Background(), "t1", "cus_1"); err != nil {
		t.Fatalf("EndPlan: %v", err)
	}
	if sub, _ := svc.store.Get(context.Background(), "t1", id); sub.Status != domain.SubscriptionCanceled {
		t.Fatalf("status = %s, want canceled", sub.Status)
	}
	if fb.finalCalls != 2 || fb.writeCalls != 1 || fb.afterCommitCalls != 1 {
		t.Errorf("plans=%d writes=%d after-commit=%d, want 2 plans, 1 write, 1 after-commit", fb.finalCalls, fb.writeCalls, fb.afterCommitCalls)
	}
}

// Two moved snapshots in a row: the cancel returns ErrPeriodMoved and the
// subscription stays as it was. The handler answers it 409.
func TestEndPlan_SnapshotMovedTwice_ReturnsErrPeriodMoved(t *testing.T) {
	store := newMemStore()
	svc := newPlanSvc(store, nil)
	fb := &fakeBiller{}
	svc.SetBiller(fb)
	id := seedActiveSub(t, svc)
	fb.writeMoved = 2

	if _, err := svc.EndPlan(context.Background(), "t1", "cus_1"); !errors.Is(err, ErrPeriodMoved) {
		t.Fatalf("EndPlan: %v, want ErrPeriodMoved", err)
	}
	if fb.finalCalls != 2 || fb.writeCalls != 0 || fb.finalizeCalls != 0 || fb.afterCommitCalls != 0 {
		t.Errorf("plans=%d writes=%d collected=%d after-commit=%d, want 2 plans and nothing written", fb.finalCalls, fb.writeCalls, fb.finalizeCalls, fb.afterCommitCalls)
	}
	if sub, err := store.Get(context.Background(), "t1", id); err != nil || sub.Status != domain.SubscriptionActive {
		t.Errorf("subscription: %v status=%s, want active", err, sub.Status)
	}
}

// Each attempt runs on the request's instant, so a second attempt plans at
// the same instant as the first.
//
// Mutation: plan each attempt on a fresh read of the server's clock, ignoring
// the caller's instant → neither plan is at the caller's instant.
func TestEndPlan_ASecondAttemptPlansAtTheCallersInstant(t *testing.T) {
	// Both instants fall on one day: the subscription's period starts at that
	// day's midnight, before the cancel, whatever the hour the test runs.
	noon := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	server := &subSteppingClock{at: noon.Add(time.Hour)}
	svc := newPlanSvc(newMemStore(), server)
	fb := &fakeBiller{}
	svc.SetBiller(fb)
	seedActiveSub(t, svc)
	fb.writeMoved = 1
	server.reads = 0

	at := noon.Add(time.Minute)
	if _, err := svc.EndPlan(clock.WithEffectiveNow(context.Background(), at), "t1", "cus_1"); err != nil {
		t.Fatalf("EndPlan: %v", err)
	}
	if len(fb.planAts) != 2 || !fb.planAts[0].Equal(at) || !fb.planAts[1].Equal(at) || server.reads != 0 {
		t.Errorf("plan instants = %v, server clock reads %d; want two, both %v, none", fb.planAts, server.reads, at)
	}
}

// An active row whose period starts after the cancel instant is not planned:
// priced from it, the final invoice would bill nothing for a period the
// subscription is already in, while the compare-and-set passes. Both
// attempts refuse it (each runs on the caller's instant), and the cancel
// returns ErrPeriodMoved with nothing planned or written.
//
// Mutation M8 (drop the period-start rule) → the cancel commits at an instant
// before its period.
func TestEndPlan_PeriodStartsAfterTheInstant_NotPlanned(t *testing.T) {
	store := newMemStore()
	svc := newPlanSvc(store, nil)
	fb := &fakeBiller{}
	svc.SetBiller(fb)
	id := seedActiveSub(t, svc)
	sub, err := store.Get(context.Background(), "t1", id)
	if err != nil || sub.CurrentBillingPeriodStart == nil {
		t.Fatalf("read the seeded subscription: %v", err)
	}
	ctx := clock.WithEffectiveNow(context.Background(), sub.CurrentBillingPeriodStart.Add(-time.Minute))

	if _, err := svc.EndPlan(ctx, "t1", "cus_1"); !errors.Is(err, ErrPeriodMoved) {
		t.Fatalf("EndPlan: %v, want ErrPeriodMoved", err)
	}
	if fb.finalCalls != 0 {
		t.Errorf("plans = %d, want 0: a row whose period starts after the instant is not priced", fb.finalCalls)
	}
	if got, err := store.Get(context.Background(), "t1", id); err != nil || got.Status != domain.SubscriptionActive {
		t.Errorf("subscription: %v status=%s, want active", err, got.Status)
	}
}

// A customer with no plan has nothing to end: EndPlan writes nothing, prices
// nothing and answers no error.
func TestEndPlan_NoPlan_NothingWritten(t *testing.T) {
	svc := newPlanSvc(newMemStore(), nil)
	fb := &fakeBiller{}
	svc.SetBiller(fb)
	id := seedActiveSub(t, svc)
	if _, err := svc.EndPlan(context.Background(), "t1", "cus_1"); err != nil {
		t.Fatalf("first EndPlan: %v", err)
	}
	plans, canceled := fb.finalCalls, svc.store.(*memStore).subs[id]
	if _, err := svc.EndPlan(context.Background(), "t1", "cus_1"); err != nil {
		t.Fatalf("second EndPlan: %v, want none", err)
	}
	if fb.finalCalls != plans || !svc.store.(*memStore).subs[id].UpdatedAt.Equal(canceled.UpdatedAt) {
		t.Errorf("the second EndPlan priced %d time(s) and changed the record, want neither", fb.finalCalls-plans)
	}
}

// sameIntervals compares rows, in start order, on plan and start, and
// ignores ends_at, which the cancel's own seal writes before it compares.
func TestSameIntervals(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(48 * time.Hour)
	row := func(plan string, start time.Time, end *time.Time) domain.PlanInterval {
		return domain.PlanInterval{PlanID: plan, StartsAt: start, EndsAt: end}
	}
	base := []domain.PlanInterval{row("pln_1", t0, nil)}
	for _, c := range []struct {
		name  string
		other []domain.PlanInterval
		same  bool
	}{
		{"identical", []domain.PlanInterval{row("pln_1", t0, nil)}, true},
		{"sealed by the cancel", []domain.PlanInterval{row("pln_1", t0, &t1)}, true},
		{"plan change applied", []domain.PlanInterval{row("pln_1", t0, &t1), row("pln_2", t1, nil)}, false},
		{"plan changed and back", []domain.PlanInterval{row("pln_1", t0, &t1), row("pln_2", t1, &t1), row("pln_1", t1, nil)}, false},
		{"plan changed", []domain.PlanInterval{row("pln_2", t0, nil)}, false},
		{"start moved", []domain.PlanInterval{row("pln_1", t1, nil)}, false},
	} {
		if got := sameIntervals(base, c.other); got != c.same {
			t.Errorf("%s: sameIntervals = %v, want %v", c.name, got, c.same)
		}
	}
	// Rows opened after a plan that read none are a change too.
	if sameIntervals(nil, base) {
		t.Error("opened after the plan read none: sameIntervals = true, want false")
	}
}
