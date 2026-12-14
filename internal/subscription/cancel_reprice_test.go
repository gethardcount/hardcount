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
// internal/billing/cancel_prices_before_tx_integration_test.go.

// One moved snapshot: the cancel prices again and commits once.
//
// Mutation M6 (one attempt) → the cancel fails.
func TestEndPlan_SnapshotMovedOnce_PricesAgainAndCommits(t *testing.T) {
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
		t.Errorf("pricings=%d writes=%d after-commit=%d, want 2 pricings, 1 write, 1 after-commit", fb.finalCalls, fb.writeCalls, fb.afterCommitCalls)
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
	if fb.finalCalls != 2 || fb.writeCalls != 0 || fb.collectCalls != 0 || fb.afterCommitCalls != 0 {
		t.Errorf("pricings=%d writes=%d collected=%d after-commit=%d, want 2 pricings and nothing written", fb.finalCalls, fb.writeCalls, fb.collectCalls, fb.afterCommitCalls)
	}
	if sub, err := store.Get(context.Background(), "t1", id); err != nil || sub.Status != domain.SubscriptionActive {
		t.Errorf("subscription: %v status=%s, want active", err, sub.Status)
	}
}

// Each attempt runs on the request's instant, so a second attempt prices at
// the same instant as the first.
//
// Mutation: price each attempt on a fresh read of the server's clock,
// ignoring the caller's instant → neither pricing is at the caller's instant.
func TestEndPlan_ASecondAttemptPricesAtTheCallersInstant(t *testing.T) {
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
	if len(fb.pricedAts) != 2 || !fb.pricedAts[0].Equal(at) || !fb.pricedAts[1].Equal(at) || server.reads != 0 {
		t.Errorf("pricing instants = %v, server clock reads %d; want two, both %v, none", fb.pricedAts, server.reads, at)
	}
}

// An active row whose period starts after the cancel instant is not priced:
// priced from it, the final invoice would bill nothing for a period the
// subscription is already in, while the compare-and-set passes. Both
// attempts refuse it (each runs on the caller's instant), and the cancel
// returns ErrPeriodMoved with nothing priced or written.
//
// Mutation M8 (drop the period-start rule) → the cancel commits at an instant
// before its period.
func TestEndPlan_PeriodStartsAfterTheInstant_NotPriced(t *testing.T) {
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
		t.Errorf("pricings = %d, want 0: a row whose period starts after the instant is not priced", fb.finalCalls)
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
	pricings, canceled := fb.finalCalls, svc.store.(*memStore).subs[id]
	if _, err := svc.EndPlan(context.Background(), "t1", "cus_1"); err != nil {
		t.Fatalf("second EndPlan: %v, want none", err)
	}
	if fb.finalCalls != pricings || !svc.store.(*memStore).subs[id].UpdatedAt.Equal(canceled.UpdatedAt) {
		t.Errorf("the second EndPlan priced %d time(s) and changed the record, want neither", fb.finalCalls-pricings)
	}
}
