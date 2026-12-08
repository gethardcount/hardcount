package subscription_test

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/subscription/subscriptiontest"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestEndPlan_OneWinnerUnderContention is the regression test for COR-4c:
// a cancel previously read the subscription in one tx and wrote the updated
// status back in a separate tx, so N goroutines could each observe status
// "active", each pass the transition check, and each issue an UPDATE — the
// final write wins but every caller returns success. Callers that then acted
// on that "success" (e.g. credit-refund, email dispatch) would fire N times.
// The end checks under the customer-rules lock that the record it priced is
// still the customer's active one (planEnd.checkTx), so exactly one caller
// ends the record and writes its audit row. The rest find the plan already
// ended, change nothing and answer no error.
func TestEndPlan_OneWinnerUnderContention(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)

	store := subscription.NewPostgresStore(db)
	logger := audit.NewLogger(db)
	svc := subscription.NewService(store, nil)
	svc.SetCustomerReader(customer.NewPostgresStore(db))
	svc.SetAuditLogger(logger)
	tenantID := testutil.CreateTestTenant(t, db, "Sub Cancel Race")
	subID := seedActiveSubscription(t, db, tenantID, "cus_cancel_race", "plan_cancel_race", "sub-cancel-race")
	seeded, err := svc.Get(ctx, tenantID, subID)
	if err != nil {
		t.Fatalf("get seeded sub: %v", err)
	}

	const goroutines = 20
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Go(func() {
			if _, err := svc.EndPlan(ctx, tenantID, seeded.CustomerID); err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
	wg.Wait()

	rows, _, err := logger.Query(ctx, tenantID, audit.QueryFilter{ResourceType: "subscription", ResourceID: subID})
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	if len(rows) != 1 || rows[0].Action != domain.AuditActionCancel {
		t.Fatalf("expected exactly 1 cancel audit row, got %+v", rows)
	}

	final, err := svc.Get(ctx, tenantID, subID)
	if err != nil {
		t.Fatalf("get final sub: %v", err)
	}
	if final.Status != domain.SubscriptionCanceled {
		t.Fatalf("final status = %s, want canceled", final.Status)
	}
	if final.CanceledAt == nil {
		t.Fatal("canceled_at must be set after successful cancel")
	}
}

// TestEndPlan_UnknownCustomerIsNotFound: a customer id that is not the
// caller's is ErrNotFound (HTTP 404 upstream), not an empty success.
func TestEndPlan_UnknownCustomerIsNotFound(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)

	svc := subscription.NewService(subscription.NewPostgresStore(db), nil)
	svc.SetCustomerReader(customer.NewPostgresStore(db))
	tenantID := testutil.CreateTestTenant(t, db, "Sub Transitions")

	if _, err := svc.EndPlan(ctx, tenantID, "hc_cus_does_not_exist"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("EndPlan for an unknown customer: %v, want ErrNotFound", err)
	}
}

// TestCancelTx_RefusesAnEndedRecord: CancelTx ends only an active record.
// Sent again with the snapshot that ended it, it is refused as already
// ended and does not bill; an unknown id is ErrNotFound. Every caller checks
// the record under the customer-rules lock first, so only CancelTx's own
// WHERE stands between a caller that skipped that check and a second final
// invoice.
//
// Mutation-verify: drop the status conditions from CancelTx's UPDATE → the
// second end bills again.
func TestCancelTx_RefusesAnEndedRecord(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	store := subscription.NewPostgresStore(db)
	tenantID := testutil.CreateTestTenant(t, db, "CancelTx ended")
	subID := seedActiveSubscription(t, db, tenantID, "cus_canceltx", "plan_canceltx", "sub-canceltx")
	sub, err := store.Get(ctx, tenantID, subID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	snap := subscription.SnapshotOf(sub)
	bills := 0
	bill := func(*sql.Tx, domain.Subscription) error { bills++; return nil }

	if _, err := subscriptiontest.CancelWithBill(ctx, store, tenantID, subID, snap, time.Now().UTC(), bill); err != nil {
		t.Fatalf("first end: %v", err)
	}
	_, err = subscriptiontest.CancelWithBill(ctx, store, tenantID, subID, snap, time.Now().UTC(), bill)
	if !errors.Is(err, errs.ErrInvalidState) {
		t.Fatalf("second end with the same snapshot: %v, want InvalidState (already ended)", err)
	}
	if bills != 1 {
		t.Fatalf("billFn ran %d times, want 1", bills)
	}

	err = store.WithCustomerRulesLock(ctx, tenantID, sub.CustomerID, func(tx *sql.Tx, _ domain.CustomerStatus) error {
		_, err := store.CancelTx(ctx, tx, "hc_sub_does_not_exist", snap, time.Now().UTC(), bill)
		return err
	})
	if !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("unknown id: %v, want ErrNotFound", err)
	}
}

// TestCreate_SecondActiveRecordIsCustomerHasPlan: a second active record for
// a customer is refused by migration 00283's unique index, answered as
// customer_has_plan. The plan routes end the old record first, so only a
// defect reaches it; the answer must still be that code, never a 500 or
// already_exists on code.
//
// Mutation-verify: drop the index's case from createInTx's error mapping →
// the answer is already_exists on code.
func TestCreate_SecondActiveRecordIsCustomerHasPlan(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	store := subscription.NewPostgresStore(db)
	tenantID := testutil.CreateTestTenant(t, db, "Second active record")
	subID := seedActiveSubscription(t, db, tenantID, "cus_second", "plan_second", "sub-second-1")
	first, err := store.Get(ctx, tenantID, subID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	now := time.Now().UTC()
	_, err = store.Create(ctx, tenantID, domain.Subscription{
		Code: "sub-second-2", DisplayName: "Second", CustomerID: first.CustomerID, PlanID: first.PlanID,
		Status: domain.SubscriptionActive, StartedAt: &now,
		CurrentBillingPeriodStart: &now, CurrentBillingPeriodEnd: bivPE(now),
	})
	if code := errs.Code(err); code != "customer_has_plan" {
		t.Fatalf("second active record: %v (code %q), want customer_has_plan", err, code)
	}
}

// seedActiveSubscription creates the FK chain (customer → plan → subscription)
// and returns an active subscription's ID ready for state-transition testing.
func seedActiveSubscription(t *testing.T, db *postgres.DB, tenantID, custExt, planCode, subCode string) string {
	t.Helper()
	ctx := postgres.WithLivemode(context.Background(), false)

	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: custExt, DisplayName: "Transition Tester",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	plan, err := pricing.NewPostgresStore(db).CreatePlan(ctx, tenantID, domain.Plan{
		Code: planCode, Name: "Transition Plan", Currency: "USD",
		Status: domain.PlanActive,
	})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}

	now := time.Now().UTC()
	sub, err := subscription.NewPostgresStore(db).Create(ctx, tenantID, domain.Subscription{
		Code: subCode, DisplayName: "Transition Sub",
		CustomerID:                cust.ID,
		Status:                    domain.SubscriptionActive,
		StartedAt:                 &now,
		CurrentBillingPeriodStart: &now, CurrentBillingPeriodEnd: bivPE(now),
		PlanID: plan.ID,
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	return sub.ID
}

// --- HA-readiness hazard 5 root fix (2026-08-30, ADR-114 PR-B) ---

// TestClosePeriodTx_CASOneWinner locks ADR-115's one period guard on real
// Postgres: ClosePeriodTx proves the caller's PeriodSnapshot (status, period
// start, next_billing_at) in the WHERE of the UPDATE that takes the row lock,
// so of N closers planning from the same snapshot exactly one commits and the
// rest write nothing. Two racing shapes: the TRUNCATION shape (the period
// start kept and next_billing_at moved — only next_billing_at distinguishes
// the winner) and the CLOSE shape (start and next_billing_at both move). A backward
// re-stamp from a FRESH snapshot succeeds (the guard refuses a stale
// snapshot, not a direction), and a concurrent immediate cancel defeats every
// closer through the status predicate.
//
// Mutation-verify: drop `next_billing_at IS NOT DISTINCT FROM $8` → the
// truncation race has 20 winners; drop `status = $6` → the cancel subcase
// re-anchors a canceled sub.
func TestClosePeriodTx_CASOneWinner(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	store := subscription.NewPostgresStore(db)
	tenantID := testutil.CreateTestTenant(t, db, "Period CAS")

	p0 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	p1 := p0.AddDate(0, 1, 0)

	// race runs 20 closers from ONE snapshot; racer i's target period is
	// [start(i), p1 + (i+1) months) so the row afterwards names its winner.
	// Returns the winner's index.
	race := func(t *testing.T, subID string, start func(i int) time.Time) int {
		t.Helper()
		sub, err := store.Get(ctx, tenantID, subID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		expected := subscription.SnapshotOf(sub) // {active, p0, p1}: what every racer read

		const racers = 20
		type outcome struct {
			i   int
			err error
		}
		results := make(chan outcome, racers)
		begin := make(chan struct{})
		var wg sync.WaitGroup
		for i := range racers {
			wg.Go(func() {
				<-begin
				target := p1.AddDate(0, i+1, 0)
				err := store.WithTenantTx(ctx, tenantID, func(tx *sql.Tx) error {
					return store.ClosePeriodTx(ctx, tx, tenantID, subID, expected, start(i), target, target)
				})
				results <- outcome{i: i, err: err}
			})
		}
		close(begin)
		wg.Wait()
		close(results)

		winner, moved := -1, 0
		for r := range results {
			switch {
			case r.err == nil:
				if winner != -1 {
					t.Fatalf("two winners: racer %d and racer %d both committed", winner, r.i)
				}
				winner = r.i
			case errors.Is(r.err, subscription.ErrPeriodMoved):
				moved++
			default:
				t.Fatalf("racer %d: unexpected error %v", r.i, r.err)
			}
		}
		if winner == -1 || moved != racers-1 {
			t.Fatalf("winner=%d moved=%d, want exactly one winner and %d ErrPeriodMoved", winner, moved, racers-1)
		}
		after, err := store.Get(ctx, tenantID, subID)
		if err != nil {
			t.Fatalf("get after race: %v", err)
		}
		wantNext := p1.AddDate(0, winner+1, 0)
		if after.NextBillingAt == nil || !after.NextBillingAt.Equal(wantNext) || !after.CurrentBillingPeriodStart.Equal(start(winner)) {
			t.Fatalf("row after race = [%v, next %v), want the winner's [%v, next %v)", after.CurrentBillingPeriodStart, after.NextBillingAt, start(winner), wantNext)
		}
		return winner
	}

	t.Run("truncation shape: start kept, next_billing_at decides", func(t *testing.T) {
		subID := seedActiveSubscription(t, db, tenantID, "cus_cas_tr", "plan_cas_tr", "sub-cas-tr")
		subscriptiontest.SetBillingCycle(t, ctx, db, tenantID, subID, p0, p1, p1)
		race(t, subID, func(int) time.Time { return p0 })
	})

	t.Run("close shape: start and next_billing_at move", func(t *testing.T) {
		subID := seedActiveSubscription(t, db, tenantID, "cus_cas_cl", "plan_cas_cl", "sub-cas-cl")
		subscriptiontest.SetBillingCycle(t, ctx, db, tenantID, subID, p0, p1, p1)
		race(t, subID, func(int) time.Time { return p1 })

		after, err := store.Get(ctx, tenantID, subID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		stale := subscription.PeriodSnapshot{Start: &p0, Next: &p1, Status: domain.SubscriptionActive}

		// Backward is legal from a FRESH snapshot.
		fresh := subscription.SnapshotOf(after)
		truncated := p1.Add(24 * time.Hour)
		if err := store.WithTenantTx(ctx, tenantID, func(tx *sql.Tx) error {
			return store.ClosePeriodTx(ctx, tx, tenantID, subID, fresh, p1, truncated, truncated)
		}); err != nil {
			t.Fatalf("backward re-stamp from a fresh snapshot must succeed: %v", err)
		}
		// ...and the snapshot the racers held is still refused.
		err = store.WithTenantTx(ctx, tenantID, func(tx *sql.Tx) error {
			return store.ClosePeriodTx(ctx, tx, tenantID, subID, stale, p1, truncated, truncated)
		})
		if !errors.Is(err, subscription.ErrPeriodMoved) {
			t.Fatalf("stale snapshot after the race: got %v, want ErrPeriodMoved", err)
		}
	})

	t.Run("immediate cancel first defeats every closer", func(t *testing.T) {
		cancelSubID := seedActiveSubscription(t, db, tenantID, "cus_cas_cxl", "plan_cas_cxl", "sub-cas-cxl")
		subscriptiontest.SetBillingCycle(t, ctx, db, tenantID, cancelSubID, p0, p1, p1)
		read, err := store.Get(ctx, tenantID, cancelSubID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		snap := subscription.SnapshotOf(read)
		if _, err := subscriptiontest.CancelWithBill(ctx, store, tenantID, cancelSubID, snap, clock.Now(ctx), nil); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		for i := range 3 {
			err := store.WithTenantTx(ctx, tenantID, func(tx *sql.Tx) error {
				return store.ClosePeriodTx(ctx, tx, tenantID, cancelSubID, snap, p1, p1.AddDate(0, 1, 0), p1.AddDate(0, 1, 0))
			})
			if !errors.Is(err, subscription.ErrPeriodMoved) {
				t.Fatalf("closer %d on a canceled sub: got %v, want ErrPeriodMoved", i, err)
			}
		}
		canceled, err := store.Get(ctx, tenantID, cancelSubID)
		if err != nil {
			t.Fatalf("get canceled: %v", err)
		}
		if canceled.Status != domain.SubscriptionCanceled || !canceled.CurrentBillingPeriodStart.Equal(p0) || canceled.NextBillingAt == nil || !canceled.NextBillingAt.Equal(p1) {
			t.Fatalf("canceled sub's period must be untouched: status=%s period=[%v, next %v)", canceled.Status, canceled.CurrentBillingPeriodStart, canceled.NextBillingAt)
		}
	})
}
