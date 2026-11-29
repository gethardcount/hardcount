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

// Plan changes to one subscription that meet under its row lock (#1270).
//
// A plan change runs its checks before its transaction, then again on the
// state it finds under the subscription row lock. The tests here hold that
// lock in a transaction of their own, send the changes, wait until each is
// blocked on it, and then let them go. The subscription store, its
// transactions and its locks are real Postgres.

// raceMeter (with the tenant id after it) is billed by both the meter-a and
// the meter-b plan: one subscription may have an item on one of them, never
// on both.
const raceMeter = "mtr_item_race_tokens"

type itemRaceRig struct {
	ctx      context.Context
	db       *postgres.DB
	tenantID string
	store    *PostgresStore
	h        *Handler
	plans    map[string]domain.Plan // by code
	subID    string
	itemID   string
	keeperID string
}

// newItemRaceRig seeds an active subscription for June 2026 with two items:
// one seat of the basic plan and one of the keeper plan. Every plan bills in
// advance.
func newItemRaceRig(t *testing.T, db *postgres.DB, name string) *itemRaceRig {
	t.Helper()
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, name)

	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_item_race", DisplayName: "Item Race",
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
	created, err := store.Create(ctx, tenantID, domain.Subscription{
		Code: "sub-item-race", DisplayName: "Item Race", CustomerID: cust.ID,
		Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
		StartedAt:                 &proPeriodStart,
		CurrentBillingPeriodStart: &proPeriodStart,
		CurrentBillingPeriodEnd:   &proPeriodEnd,
		NextBillingAt:             &proPeriodEnd,
		Items: []domain.SubscriptionItem{
			{PlanID: plans["basic"].ID, Quantity: 1},
			{PlanID: plans["keeper"].ID, Quantity: 1},
		},
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	r := &itemRaceRig{ctx: ctx, db: db, tenantID: tenantID, store: store, plans: plans, subID: created.ID}
	for _, it := range created.Items {
		switch it.PlanID {
		case plans["basic"].ID:
			r.itemID = it.ID
		case plans["keeper"].ID:
			r.keeperID = it.ID
		}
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

// schedule sends a plan change of itemID to planID at `at`.
func (r *itemRaceRig) schedule(at time.Time, itemID, planID string) *httptest.ResponseRecorder {
	ctx := clock.WithEffectiveNow(auth.WithTenantID(r.ctx, r.tenantID), at)
	body, _ := json.Marshal(PlanChangeInput{NewPlanID: planID})
	rr := httptest.NewRecorder()
	r.h.updateItem(rr, updateItemURL(ctx, r.subID, itemID, body))
	return rr
}

// whileHeld runs each send while a transaction of the test holds the
// subscription row, as a writer in the middle of its change does. When every
// send is blocked on the row, the transaction commits and the sends go on.
// The responses come back in the order of sends.
func (r *itemRaceRig) whileHeld(t *testing.T, sends ...func() *httptest.ResponseRecorder) []*httptest.ResponseRecorder {
	t.Helper()
	tx, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	committed := false
	defer func() {
		if !committed {
			postgres.Rollback(tx) // a failed wait must not leave the row held
		}
	}()
	if _, err := r.store.LockForItemChangeTx(r.ctx, tx, r.tenantID, r.subID); err != nil {
		t.Fatalf("lock subscription: %v", err)
	}

	out := make([]*httptest.ResponseRecorder, len(sends))
	var wg sync.WaitGroup
	for i, send := range sends {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = send()
		}()
	}
	testutil.WaitForLockWaiters(t, r.ctx, testutil.AdminPool(t), "subscription", len(sends))

	if err := tx.Commit(); err != nil {
		t.Fatalf("commit the held change: %v", err)
	}
	committed = true
	wg.Wait()
	return out
}

// liveItems is the subscription's items now.
func (r *itemRaceRig) liveItems(t *testing.T) []domain.SubscriptionItem {
	t.Helper()
	sub, err := r.store.Get(r.ctx, r.tenantID, r.subID)
	if err != nil {
		t.Fatalf("get subscription: %v", err)
	}
	return sub.Items
}

func (r *itemRaceRig) item(t *testing.T) domain.SubscriptionItem {
	t.Helper()
	for _, it := range r.liveItems(t) {
		if it.ID == r.itemID {
			return it
		}
	}
	t.Fatalf("item %s is not on the subscription", r.itemID)
	return domain.SubscriptionItem{}
}

// TestItemChange_ChecksRunUnderTheLock: two plan changes on the two items of
// one subscription, onto plans that bill one meter, reach the subscription
// row together. Each passed its meter check before the lock, reading the
// other item as it was. The one that gets the lock second runs the check
// again on the items it finds there, sees the plan the first scheduled, and
// is refused: a plan a change schedules is billed from the period end, so it
// counts as billing the meter.
//
// Mutation-verify: drop the meter check after the lock in SchedulePlanChange
// and both changes are written.
func TestItemChange_ChecksRunUnderTheLock(t *testing.T) {
	db := testutil.SetupTestDB(t)
	r := newItemRaceRig(t, db, "Item Checks")
	at := proNow.Add(time.Hour)
	rrs := r.whileHeld(t,
		func() *httptest.ResponseRecorder { return r.schedule(at, r.itemID, r.plans["meter-a"].ID) },
		func() *httptest.ResponseRecorder { return r.schedule(at, r.keeperID, r.plans["meter-b"].ID) },
	)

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
	for _, it := range r.liveItems(t) {
		if it.PendingPlanID == r.plans["meter-a"].ID || it.PendingPlanID == r.plans["meter-b"].ID {
			onMeter++
		}
	}
	if onMeter != 1 {
		t.Errorf("%d items have a change onto a plan billing %s scheduled, want 1", onMeter, raceMeter)
	}
}

// TestItemWriters_SubscriptionRowFirst_NoDeadlock pins the lock order of
// item writers: every writer of subscription_items takes the subscription row
// first. Here a plan change holds the row and is about to write the item
// while the billing run applies the scheduled change due at the period end
// (ApplyDuePendingItemPlansAtomic). The apply waits for the row, so the two
// run one after the other: the change replaces the scheduled plan, and the
// apply then moves the item onto it.
//
// Mutation-verify: drop lockSubscriptionRow from
// ApplyDuePendingItemPlansAtomic and the apply never waits on the
// subscription row.
func TestItemWriters_SubscriptionRowFirst_NoDeadlock(t *testing.T) {
	db := testutil.SetupTestDB(t)
	r := newItemRaceRig(t, db, "Item Writers Lock Order")
	ctx := clock.WithEffectiveNow(r.ctx, proNow)
	// A scheduled change to the keeper plan, due at the period end.
	seed, err := db.BeginTx(ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := r.store.SetItemPendingPlanTx(ctx, seed, r.tenantID, r.itemID, r.plans["keeper"].ID, proPeriodEnd); err != nil {
		postgres.Rollback(seed)
		t.Fatalf("schedule plan change: %v", err)
	}
	if err := seed.Commit(); err != nil {
		t.Fatalf("commit the scheduled change: %v", err)
	}

	// The plan change's order: the subscription row first ...
	tx, err := db.BeginTx(ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := r.store.LockForItemChangeTx(ctx, tx, r.tenantID, r.subID); err != nil {
		t.Fatalf("lock subscription: %v", err)
	}
	// ... while the billing run applies the scheduled change.
	applied := make(chan error, 1)
	go func() {
		_, err := r.store.ApplyDuePendingItemPlansAtomic(ctx, r.tenantID, r.subID, proPeriodEnd, proPeriodEnd)
		applied <- err
	}()
	testutil.WaitForLockWaiter(t, r.ctx, testutil.AdminPool(t), "subscription")
	// ... then the plan change writes the item.
	_, changeErr := r.store.SetItemPendingPlanTx(ctx, tx, r.tenantID, r.itemID, r.plans["pro"].ID, proPeriodEnd)
	if changeErr == nil {
		changeErr = tx.Commit()
	}
	applyErr := <-applied
	if changeErr != nil || applyErr != nil {
		t.Fatalf("plan change: %v; scheduled-plan apply: %v; want both to succeed, one after the other", changeErr, applyErr)
	}
	if it := r.item(t); it.PlanID != r.plans["pro"].ID || it.PendingPlanID != "" {
		t.Fatalf("item = plan %s pending %q, want the pro plan and nothing scheduled", it.PlanID, it.PendingPlanID)
	}
}
