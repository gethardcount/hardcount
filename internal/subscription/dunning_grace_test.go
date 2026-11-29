package subscription

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
)

// Dunning's final cancel waits for the invoice grace (ADR-120 amendment
// 2026-10-22); the operator's writes close the ended period at once. These
// tests pin which closes wait, on the in-memory store with a biller that
// closes whole periods the way the engine does. The real-Postgres proof is
// api.TestInvoiceGrace_DunningCancelWaitsForTheGrace and its siblings.

var (
	graceB  = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	graceP2 = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
)

const testGrace = time.Hour

// periodBiller closes every period whose end is at or before now less the
// grace it is given, as Engine.BillDue does, and records each grace.
type periodBiller struct {
	store  *memStore
	clk    clock.Clock
	graces []time.Duration
}

func (b *periodBiller) BillDue(ctx context.Context, _, id string, grace time.Duration) (int, error) {
	b.graces = append(b.graces, grace)
	sub := b.store.subs[id]
	n := 0
	for sub.NextBillingAt != nil && !sub.NextBillingAt.After(b.clk.Now(ctx).Add(-grace)) {
		start := *sub.NextBillingAt
		end := start.AddDate(0, 1, 0)
		sub.CurrentBillingPeriodStart, sub.CurrentBillingPeriodEnd, sub.NextBillingAt = &start, &end, &end
		n++
	}
	b.store.subs[id] = sub
	return n, nil
}

type graceFixture struct {
	store  *memStore
	svc    *Service
	biller *periodBiller
	subID  string
}

// newGraceFixture is an active subscription whose period ends at periodEnd,
// served at now with a 1h invoice grace. Its plan bills its base fee in
// arrears, so a cancel in the gap after the period's end closes the period
// and cancels now.
func newGraceFixture(t *testing.T, periodEnd, now time.Time) *graceFixture {
	t.Helper()
	store := newMemStore()
	clk := clock.NewFake(now)
	subID, _ := seedSubWithItemAt(t, store, "t1", "cus_1", "plan_a", periodEnd.AddDate(0, -1, 0), periodEnd)
	sub := store.subs[subID]
	next := periodEnd
	sub.NextBillingAt = &next
	store.subs[subID] = sub
	biller := &periodBiller{store: store, clk: clk}
	svc := NewService(store, clk)
	svc.SetDueBiller(biller)
	svc.SetPlanReader(&fakePlanReader{plans: map[string]domain.Plan{
		"plan_a": {ID: "plan_a", BaseAmountCents: 1000, BaseBillTiming: domain.BillInArrears},
	}})
	svc.SetInvoiceGrace(testGrace)
	return &graceFixture{store: store, svc: svc, biller: biller, subID: subID}
}

func (f *graceFixture) sub() domain.Subscription { return f.store.subs[f.subID] }

// dunningCancel runs dunning's final cancel.
func (f *graceFixture) dunningCancel() error {
	_, err := f.svc.CancelForDunning(context.Background(), "t1", f.subID)
	return err
}

func wantGraceWait(t *testing.T, err error, until time.Time) {
	t.Helper()
	var g *InsideInvoiceGraceError
	if !errors.As(err, &g) {
		t.Fatalf("err = %v, want InsideInvoiceGraceError", err)
	}
	if !g.Until.Equal(until) {
		t.Fatalf("waits until %v, want %v", g.Until, until)
	}
}

// The close is asked with the grace and closes nothing; the guard after it
// answers the wait. Mutation checks: remove the guard from closeEndedPeriods
// → the cancel applies; pass 0 to BillDue → April closes.
func TestDunningCancel_InsideTheGrace_WaitsAndBillsNothing(t *testing.T) {
	f := newGraceFixture(t, graceB, graceB.Add(5*time.Minute))
	wantGraceWait(t, f.dunningCancel(), graceB.Add(testGrace))
	if len(f.biller.graces) != 1 || f.biller.graces[0] != testGrace {
		t.Fatalf("graces=%v, want one close with the grace", f.biller.graces)
	}
	if f.sub().Status == domain.SubscriptionCanceled || !f.sub().CurrentBillingPeriodStart.Equal(graceB.AddDate(0, -1, 0)) {
		t.Fatalf("status=%s period start=%v, want nothing changed", f.sub().Status, f.sub().CurrentBillingPeriodStart)
	}
}

// Mutation check: pass the grace from the operator's paths → they wait too.
// The schedule goes through CloseEndedPeriodFirst, the pre-step of every
// write other than a cancel; the cancel closes through its own attempt.
func TestOperatorWrites_InsideTheGrace_CloseNow(t *testing.T) {
	now := graceB.Add(5 * time.Minute)
	t.Run("schedule cancel", func(t *testing.T) {
		f := newGraceFixture(t, graceB, now)
		if _, err := f.svc.ScheduleCancel(context.Background(), "t1", f.subID); err != nil {
			t.Fatalf("ScheduleCancel: %v", err)
		}
		if len(f.biller.graces) != 1 || f.biller.graces[0] != 0 || !f.sub().CurrentBillingPeriodStart.Equal(graceB) || !f.sub().CancelAtPeriodEnd {
			t.Fatalf("graces=%v period start=%v cancel_at_period_end=%v, want one close with no grace, May running, scheduled", f.biller.graces, f.sub().CurrentBillingPeriodStart, f.sub().CancelAtPeriodEnd)
		}
	})
	t.Run("cancel", func(t *testing.T) {
		f := newGraceFixture(t, graceB, now)
		if _, err := f.svc.Cancel(context.Background(), "t1", f.subID); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		if len(f.biller.graces) != 1 || f.biller.graces[0] != 0 || f.sub().Status != domain.SubscriptionCanceled {
			t.Fatalf("graces=%v status=%s, want one close with no grace and canceled", f.biller.graces, f.sub().Status)
		}
	})
}

// The cases where dunning's cancel does not wait.
func TestDunningCancel_ClosesWhenNoGraceApplies(t *testing.T) {
	cases := []struct {
		name      string
		now       time.Time
		grace     time.Duration
		wantGrace time.Duration
	}{
		{"grace 0", graceB.Add(5 * time.Minute), 0, 0},
		{"past the grace", graceB.Add(testGrace), testGrace, testGrace},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newGraceFixture(t, graceB, c.now)
			f.svc.SetInvoiceGrace(c.grace)
			if err := f.dunningCancel(); err != nil {
				t.Fatalf("cancel: %v", err)
			}
			if len(f.biller.graces) != 1 || f.biller.graces[0] != c.wantGrace {
				t.Fatalf("graces=%v, want one close with grace %v", f.biller.graces, c.wantGrace)
			}
			if f.sub().Status != domain.SubscriptionCanceled || !f.sub().CurrentBillingPeriodStart.Equal(graceB) {
				t.Fatalf("status=%s period start=%v, want canceled with May running", f.sub().Status, f.sub().CurrentBillingPeriodStart)
			}
		})
	}
}

// TestDunningCancel_CatchUp_ClosesTheOlderPeriodAndWaits: April and May both
// ended unbilled. Dunning's cancel at Jun 1 00:05 closes April, which is past
// its grace, and waits for May's.
//
// Mutation check: pass 0 to BillDue from closeEndedPeriods → May closes too.
func TestDunningCancel_CatchUp_ClosesTheOlderPeriodAndWaits(t *testing.T) {
	f := newGraceFixture(t, graceB, graceP2.Add(5*time.Minute))
	wantGraceWait(t, f.dunningCancel(), graceP2.Add(testGrace))
	if len(f.biller.graces) != 1 || f.biller.graces[0] != testGrace {
		t.Fatalf("graces=%v, want one close with the grace", f.biller.graces)
	}
	if !f.sub().CurrentBillingPeriodStart.Equal(graceB) || f.sub().Status == domain.SubscriptionCanceled {
		t.Fatalf("period start=%v status=%s, want April closed, May open, not canceled", f.sub().CurrentBillingPeriodStart, f.sub().Status)
	}
}
