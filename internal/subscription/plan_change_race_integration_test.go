package subscription

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// Plan changes that meet under a lock (#1270).
//
// A plan change runs its checks before its transaction, then again on the
// state it finds under the subscription row lock and the customer-rules
// lock. The tests here hold those locks in a transaction of their own, send
// the changes, wait until each is blocked, and then let them go. The
// subscription store, its transactions and its locks are real Postgres.

// raceMeter (with the tenant id after it) is billed by both the meter-a and
// the meter-b plan: one customer's live subscriptions may bill it from one of
// them, never from both.
const raceMeter = "mtr_plan_race_tokens"

type planRaceRig struct {
	ctx      context.Context
	db       *postgres.DB
	tenantID string
	store    *PostgresStore
	h        *Handler
	plans    map[string]domain.Plan // by code
	// subID is an active subscription on the basic plan, and otherID one on
	// the keeper plan, of the same customer.
	subID   string
	otherID string
}

// newPlanRaceRig seeds two active subscriptions of one customer for June
// 2026: one on the basic plan and one on the keeper plan. Every plan bills
// in advance.
func newPlanRaceRig(t *testing.T, db *postgres.DB, name string) *planRaceRig {
	t.Helper()
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, name)

	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_plan_race", DisplayName: "Plan Race",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	plans := map[string]domain.Plan{}
	for _, pm := range []struct {
		p      domain.Plan
		meters []string
	}{
		{domain.Plan{Code: "basic", Name: "Basic", BillingInterval: domain.BillingMonthly, BaseAmountCents: 3000}, nil},
		{domain.Plan{Code: "pro", Name: "Pro", BillingInterval: domain.BillingMonthly, BaseAmountCents: 6000}, nil},
		{domain.Plan{Code: "keeper", Name: "Keeper", BillingInterval: domain.BillingMonthly, BaseAmountCents: 1000}, nil},
		{domain.Plan{Code: "meter-a", Name: "Meter A", BillingInterval: domain.BillingMonthly, BaseAmountCents: 4000}, []string{raceMeter + "_" + tenantID}},
		{domain.Plan{Code: "meter-b", Name: "Meter B", BillingInterval: domain.BillingMonthly, BaseAmountCents: 2000}, []string{raceMeter + "_" + tenantID}},
	} {
		p := pm.p
		p.Currency = "USD"
		p.BaseBillTiming = domain.BillInAdvance
		p.Status = domain.PlanActive
		plans[p.Code] = createPlanPricing(t, db, ctx, tenantID, p, pm.meters...)
	}

	store := NewPostgresStore(db)
	create := func(code, planID string) string {
		t.Helper()
		created, err := store.Create(ctx, tenantID, domain.Subscription{
			Code: code, DisplayName: code, CustomerID: cust.ID,
			Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
			StartedAt:                 &proPeriodStart,
			CurrentBillingPeriodStart: &proPeriodStart,
			CurrentBillingPeriodEnd:   &proPeriodEnd,
			NextBillingAt:             &proPeriodEnd,
			PlanID:                    planID,
		})
		if err != nil {
			t.Fatalf("create subscription %s: %v", code, err)
		}
		return created.ID
	}
	r := &planRaceRig{ctx: ctx, db: db, tenantID: tenantID, store: store, plans: plans,
		subID:   create("sub-plan-race", plans["basic"].ID),
		otherID: create("sub-plan-race-other", plans["keeper"].ID),
	}

	byID := make(map[string]domain.Plan, len(plans))
	for _, p := range plans {
		byID[p.ID] = p
	}
	svc := NewService(store, nil)
	svc.SetPlanReader(&plansMock{plans: byID})
	svc.SetPlanMeterReader(pricing.NewPostgresStore(db))
	r.h = NewHandler(svc)
	return r
}

// schedule sends a plan change of subscription subID to planID at `at`.
func (r *planRaceRig) schedule(at time.Time, subID, planID string) *httptest.ResponseRecorder {
	ctx := clock.WithEffectiveNow(auth.WithTenantID(r.ctx, r.tenantID), at)
	body, _ := json.Marshal(PlanChangeInput{PlanID: planID})
	rr := httptest.NewRecorder()
	r.h.schedulePlanChange(rr, planChangeRequest(ctx, http.MethodPost, subID, body))
	return rr
}

// sub is subscription id as stored now.
func (r *planRaceRig) sub(t *testing.T, id string) domain.Subscription {
	t.Helper()
	sub, err := r.store.Get(r.ctx, r.tenantID, id)
	if err != nil {
		t.Fatalf("get subscription: %v", err)
	}
	return sub
}

// TestPlanChange_ChecksRunUnderTheLock: plan changes on the two
// subscriptions of one customer, onto plans that bill one meter, reach the
// locks together. Each passed its meter check before its transaction,
// reading the other subscription as it was. The test holds the first
// subscription's row and the customer-rules lock, as a plan change in the
// middle of its write does: one change waits for that row, the other for
// the customer-rules lock. The one that gets the customer-rules lock second
// runs the check again on what it finds there, sees the plan the first
// scheduled, and is refused: a plan a change schedules is billed from the
// period end, so it counts as billing the meter.
//
// Mutation-verify: drop the meter check after the lock in SchedulePlanChange
// and the store's check on its write, and both changes are written.
func TestPlanChange_ChecksRunUnderTheLock(t *testing.T) {
	db := testutil.SetupTestDB(t)
	r := newPlanRaceRig(t, db, "Plan Checks")
	at := proNow.Add(time.Hour)

	tx, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	committed := false
	defer func() {
		if !committed {
			postgres.Rollback(tx) // a failed wait must not leave the locks held
		}
	}()
	if _, err := r.store.LockForPlanChangeTx(r.ctx, tx, r.tenantID, r.subID); err != nil {
		t.Fatalf("lock subscription: %v", err)
	}

	rrs := make([]*httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	for i, send := range []func() *httptest.ResponseRecorder{
		func() *httptest.ResponseRecorder { return r.schedule(at, r.subID, r.plans["meter-a"].ID) },
		func() *httptest.ResponseRecorder { return r.schedule(at, r.otherID, r.plans["meter-b"].ID) },
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rrs[i] = send()
		}()
	}
	admin := testutil.AdminPool(t)
	testutil.WaitForLockWaiter(t, r.ctx, admin, "FOR NO KEY UPDATE")
	testutil.WaitForLockWaiter(t, r.ctx, admin, "pg_advisory_xact_lock")
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit the held change: %v", err)
	}
	committed = true
	wg.Wait()

	ok, refused := 0, 0
	for _, rr := range rrs {
		switch rr.Code {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
			refused++
		}
	}
	if ok != 1 || refused != 1 {
		t.Errorf("responses %d %s / %d %s, want one 200 and one 409",
			rrs[0].Code, rrs[0].Body.String(), rrs[1].Code, rrs[1].Body.String())
	}
	onMeter := 0
	for _, id := range []string{r.subID, r.otherID} {
		if p := r.sub(t, id).PendingPlanID; p == r.plans["meter-a"].ID || p == r.plans["meter-b"].ID {
			onMeter++
		}
	}
	if onMeter != 1 {
		t.Errorf("%d subscriptions have a change onto a plan billing %s scheduled, want 1", onMeter, raceMeter)
	}
}

// TestPlanWriters_SubscriptionRowFirst_NoDeadlock pins the lock order of the
// plan writers: every writer of a subscription's plan takes the subscription
// row first. Here a plan change holds the row and is about to write while
// the billing run applies the scheduled change due at the period end
// (ApplyDuePlanChange). The apply waits for the row, so the two run one
// after the other: the change replaces the scheduled plan, and the apply then
// moves the subscription onto it.
//
// Mutation-verify: drop the row lock from ApplyDuePlanChange's first
// statement and the apply never waits on the subscription row.
func TestPlanWriters_SubscriptionRowFirst_NoDeadlock(t *testing.T) {
	db := testutil.SetupTestDB(t)
	r := newPlanRaceRig(t, db, "Plan Writers Lock Order")
	ctx := clock.WithEffectiveNow(r.ctx, proNow)
	// A scheduled change to the meter-a plan, due at the period end.
	if _, err := schedulePending(ctx, r.store, r.tenantID, r.subID, r.plans["meter-a"].ID, proPeriodEnd); err != nil {
		t.Fatalf("schedule plan change: %v", err)
	}

	// The plan change's order: the subscription row first ...
	tx, err := db.BeginTx(ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := r.store.LockForPlanChangeTx(ctx, tx, r.tenantID, r.subID); err != nil {
		t.Fatalf("lock subscription: %v", err)
	}
	// ... while the billing run applies the scheduled change.
	applied := make(chan error, 1)
	go func() {
		_, err := r.store.ApplyDuePlanChange(ctx, r.tenantID, r.subID, proPeriodEnd, proPeriodEnd)
		applied <- err
	}()
	testutil.WaitForLockWaiter(t, r.ctx, testutil.AdminPool(t), "subscriptions")
	// ... then the plan change writes.
	_, changeErr := r.store.SetPendingPlanTx(ctx, tx, r.tenantID, r.subID, r.plans["pro"].ID, proPeriodEnd)
	if changeErr == nil {
		changeErr = tx.Commit()
	}
	applyErr := <-applied
	if changeErr != nil || applyErr != nil {
		t.Fatalf("plan change: %v; scheduled-plan apply: %v; want both to succeed, one after the other", changeErr, applyErr)
	}
	if sub := r.sub(t, r.subID); sub.PlanID != r.plans["pro"].ID || sub.PendingPlanID != "" {
		t.Fatalf("subscription = plan %s pending %q, want the pro plan and nothing scheduled", sub.PlanID, sub.PendingPlanID)
	}
}
