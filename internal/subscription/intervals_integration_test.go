package subscription

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// ADR-101 integration tests: every writer that changes what an item bills
// writes its billing interval in the same tx, and the table's constraints
// turn writer bugs into loud tx failures. Real Postgres — the exclusion
// constraints and the set_livemode/RLS plumbing ARE the subject.

var (
	ivPS = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	ivPE = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
)

type ivRead struct {
	planID   string
	quantity int64
	startsAt time.Time
	endsAt   *time.Time
	source   string
}

func readItemIntervals(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, itemID string) []ivRead {
	t.Helper()
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `
		SELECT plan_id, quantity, starts_at, ends_at, source
		FROM billing_intervals WHERE subscription_item_id = $1 ORDER BY starts_at, created_at`, itemID)
	if err != nil {
		t.Fatalf("read intervals: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ivRead
	for rows.Next() {
		var r ivRead
		if err := rows.Scan(&r.planID, &r.quantity, &r.startsAt, &r.endsAt, &r.source); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

func ivPlan(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, code string, cents int64) domain.Plan {
	t.Helper()
	p, err := pricing.NewPostgresStore(db).CreatePlan(ctx, tenantID, domain.Plan{
		Code: code, Name: code, Currency: "USD",
		BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInAdvance,
		BaseAmountCents: cents, Status: domain.PlanActive,
	})
	if err != nil {
		t.Fatalf("create plan %s: %v", code, err)
	}
	return p
}

func ivCustomer(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, ext string) string {
	t.Helper()
	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: ext, DisplayName: ext,
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	return cust.ID
}

// ivEndEq is the nil-safe ends_at comparison.
func ivEndEq(p *time.Time, want time.Time) bool { return p != nil && p.Equal(want) }

// bivPS/bivPE — ADR-101 fixture stamps for active-sub literals in this
// package's other integration tests (the interval writers refuse an
// active sub with no billing period).
func bivPS(t time.Time) *time.Time { return &t }

func bivPE(t time.Time) *time.Time {
	e := t.AddDate(0, 1, 0)
	return &e
}

func ivActiveSub(t *testing.T, store *PostgresStore, ctx context.Context, tenantID, custID, code string, items []domain.SubscriptionItem) domain.Subscription {
	t.Helper()
	// Pin the create to the period start so the items' created_at lands at
	// ivPS, matching the fixture period.
	sub, err := store.Create(clock.WithEffectiveNow(ctx, ivPS), tenantID, domain.Subscription{
		Code: code, DisplayName: code, CustomerID: custID,
		Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
		StartedAt:                 &ivPS,
		CurrentBillingPeriodStart: &ivPS,
		CurrentBillingPeriodEnd:   &ivPE,
		NextBillingAt:             &ivPE,
		Items:                     items,
	})
	if err != nil {
		t.Fatalf("create sub %s: %v", code, err)
	}
	return sub
}

func TestIntervals_CreateActiveOpensPerItem(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "IV Create")
	cust := ivCustomer(t, db, ctx, tenantID, "cus_iv_create")
	planA := ivPlan(t, db, ctx, tenantID, "iv-create-a", 1000)
	planB := ivPlan(t, db, ctx, tenantID, "iv-create-b", 2000)
	store := NewPostgresStore(db)

	sub := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-create", []domain.SubscriptionItem{
		{PlanID: planA.ID, Quantity: 2}, {PlanID: planB.ID, Quantity: 1},
	})

	for _, it := range sub.Items {
		ivs := readItemIntervals(t, db, ctx, tenantID, it.ID)
		if len(ivs) != 1 {
			t.Fatalf("item %s: want 1 interval, got %d", it.ID, len(ivs))
		}
		iv := ivs[0]
		if !iv.startsAt.Equal(ivPS) || iv.endsAt != nil || iv.source != "create" || iv.planID != it.PlanID || iv.quantity != it.Quantity {
			t.Errorf("item %s: unexpected interval %+v", it.ID, iv)
		}
	}
}

// TestIntervals_ScheduledPlanApply: the boundary apply of a scheduled plan
// change ends the item's open interval at the gate and opens its successor on
// the new plan at the same quantity. An apply at an instant before the open
// interval starts is a writer bug: it fails, and nothing is written.
func TestIntervals_ScheduledPlanApply(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "IV Scheduled")
	cust := ivCustomer(t, db, ctx, tenantID, "cus_iv_sch")
	planA := ivPlan(t, db, ctx, tenantID, "iv-sch-a", 1000)
	planB := ivPlan(t, db, ctx, tenantID, "iv-sch-b", 2000)
	store := NewPostgresStore(db)
	sub := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-sch", []domain.SubscriptionItem{{PlanID: planA.ID, Quantity: 3}})
	itemID := sub.Items[0].ID

	if _, err := schedulePending(ctx, store, tenantID, itemID, planB.ID, ivPE); err != nil {
		t.Fatalf("schedule: %v", err)
	}
	if _, err := store.ApplyDuePendingItemPlansAtomic(ctx, tenantID, sub.ID, ivPE, ivPE); err != nil {
		t.Fatalf("apply: %v", err)
	}
	ivs := readItemIntervals(t, db, ctx, tenantID, itemID)
	if len(ivs) != 2 ||
		ivs[0].planID != planA.ID || ivs[0].quantity != 3 || !ivs[0].startsAt.Equal(ivPS) || !ivEndEq(ivs[0].endsAt, ivPE) ||
		ivs[1].planID != planB.ID || ivs[1].quantity != 3 || !ivs[1].startsAt.Equal(ivPE) || ivs[1].endsAt != nil || ivs[1].source != "plan_scheduled" {
		t.Fatalf("intervals after the apply: %+v, want [A×3 ivPS..ivPE) then [B×3 ivPE..open, plan_scheduled]", ivs)
	}

	// A change due before the open interval starts: the apply refuses it.
	early := ivPS.Add(10 * 24 * time.Hour)
	if _, err := schedulePending(ctx, store, tenantID, itemID, planA.ID, early); err != nil {
		t.Fatalf("schedule early: %v", err)
	}
	if _, err := store.ApplyDuePendingItemPlansAtomic(ctx, tenantID, sub.ID, early, early); err == nil {
		t.Fatal("apply at an instant before the open interval: no error, want the writer to refuse it")
	}
	if got := readItemIntervals(t, db, ctx, tenantID, itemID); len(got) != 2 {
		t.Fatalf("intervals after the refused apply: %+v, want the two above unchanged", got)
	}
}

func TestIntervals_CancelClosesAll(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "IV Cancel")
	cust := ivCustomer(t, db, ctx, tenantID, "cus_iv_cxl")
	planA := ivPlan(t, db, ctx, tenantID, "iv-cxl-a", 1000)
	planB := ivPlan(t, db, ctx, tenantID, "iv-cxl-b", 2000)
	store := NewPostgresStore(db)

	// Immediate mid-period cancel: every open interval seals at the
	// cancel instant.
	sub := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-cxl1", []domain.SubscriptionItem{
		{PlanID: planA.ID, Quantity: 1}, {PlanID: planB.ID, Quantity: 2},
	})
	at := ivPS.Add(15 * 24 * time.Hour)
	if _, err := cancelNow(clock.WithEffectiveNow(ctx, at), store, tenantID, sub.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	for _, it := range sub.Items {
		ivs := readItemIntervals(t, db, ctx, tenantID, it.ID)
		if len(ivs) != 1 || !ivEndEq(ivs[0].endsAt, at) {
			t.Fatalf("immediate cancel must seal item %s at %s: %+v", it.ID, at, ivs)
		}
	}

	// Cancel firing past the period end caps at the period end.
	sub2 := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-cxl2", []domain.SubscriptionItem{{PlanID: planA.ID, Quantity: 1}})
	late := ivPE.Add(48 * time.Hour)
	if _, err := cancelNow(clock.WithEffectiveNow(ctx, late), store, tenantID, sub2.ID); err != nil {
		t.Fatalf("late cancel: %v", err)
	}
	ivs := readItemIntervals(t, db, ctx, tenantID, sub2.Items[0].ID)
	if len(ivs) != 1 || !ivEndEq(ivs[0].endsAt, ivPE) {
		t.Fatalf("late cancel must cap the seal at period end %s: %+v", ivPE, ivs)
	}

	// A backdated fire (ADR-097 contracted-instant shape) predating the
	// open zero-widths the interval instead of minting a negative range.
	sub3 := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-cxl3", []domain.SubscriptionItem{{PlanID: planA.ID, Quantity: 1}})
	fresh3, err := store.Get(ctx, tenantID, sub3.ID)
	if err != nil {
		t.Fatalf("get sub3: %v", err)
	}
	if err := store.WithTenantTx(ctx, tenantID, func(tx *sql.Tx) error {
		_, err := store.FireScheduledCancellationTx(ctx, tx, tenantID, sub3.ID, SnapshotOf(fresh3), ivPS.Add(-time.Hour))
		return err
	}); err != nil {
		t.Fatalf("backdated fire: %v", err)
	}
	ivs = readItemIntervals(t, db, ctx, tenantID, sub3.Items[0].ID)
	if len(ivs) != 1 || !ivEndEq(ivs[0].endsAt, ivs[0].startsAt) {
		t.Fatalf("backdated cancel must zero-width the interval: %+v", ivs)
	}
}

func TestIntervals_ConstraintsRejectWriterBugs(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "IV Constraints")
	cust := ivCustomer(t, db, ctx, tenantID, "cus_iv_con")
	planA := ivPlan(t, db, ctx, tenantID, "iv-con-a", 1000)
	store := NewPostgresStore(db)
	sub := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-con", []domain.SubscriptionItem{{PlanID: planA.ID, Quantity: 1}})
	itemID := sub.Items[0].ID

	exec := func(q string, args ...any) error {
		tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer postgres.Rollback(tx)
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return err
		}
		return tx.Commit()
	}

	// Second open interval for the same item — one_open must reject.
	if err := exec(`INSERT INTO billing_intervals (tenant_id, subscription_id, subscription_item_id, plan_id, quantity, starts_at, source)
		VALUES ($1,$2,$3,$4,1,$5,'test')`, tenantID, sub.ID, itemID, planA.ID, ivPS.Add(time.Hour)); err == nil {
		t.Error("second open interval must violate billing_intervals_one_open")
	}
	// Range overlapping the open interval — no_overlap must reject.
	if err := exec(`INSERT INTO billing_intervals (tenant_id, subscription_id, subscription_item_id, plan_id, quantity, starts_at, ends_at, source)
		VALUES ($1,$2,$3,$4,1,$5,$6,'test')`, tenantID, sub.ID, itemID, planA.ID, ivPS.Add(time.Hour), ivPS.Add(2*time.Hour)); err == nil {
		t.Error("overlapping range must violate billing_intervals_no_overlap")
	}
	// ends before starts — range_check must reject.
	if err := exec(`INSERT INTO billing_intervals (tenant_id, subscription_id, subscription_item_id, plan_id, quantity, starts_at, ends_at, source)
		VALUES ($1,$2,'it_other',$3,1,$4,$5,'test')`, tenantID, sub.ID, planA.ID, ivPS, ivPS.Add(-time.Minute)); err == nil {
		t.Error("negative range must violate billing_intervals_range_check")
	}
}

// schedulePending schedules itemID's move to planID at effectiveAt on a
// transaction of its own, with the store write SchedulePlanChange makes
// after its checks.
func schedulePending(ctx context.Context, store *PostgresStore, tenantID, itemID, planID string, effectiveAt time.Time) (domain.SubscriptionItem, error) {
	var item domain.SubscriptionItem
	err := store.WithTenantTx(ctx, tenantID, func(tx *sql.Tx) error {
		var err error
		item, err = store.SetItemPendingPlanTx(ctx, tx, tenantID, itemID, planID, effectiveAt)
		return err
	})
	return item, err
}

// An item an earlier release removed in the middle of a period stays on its
// subscription with deleted_at set. Every live read leaves it out, and a plan
// change cannot be scheduled on it.
func TestIntervals_ItemAnEarlierReleaseRemoved_IsNotLive(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "IV Removed Earlier")
	cust := ivCustomer(t, db, ctx, tenantID, "cus_iv_removed")
	planA := ivPlan(t, db, ctx, tenantID, "iv-removed-a", 1000)
	planB := ivPlan(t, db, ctx, tenantID, "iv-removed-b", 2000)
	planC := ivPlan(t, db, ctx, tenantID, "iv-removed-c", 3000)
	store := NewPostgresStore(db)
	sub := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-removed", []domain.SubscriptionItem{
		{PlanID: planA.ID, Quantity: 1}, {PlanID: planB.ID, Quantity: 1},
	})
	removed := sub.Items[1].ID
	testutil.EarlierReleaseItemRemoval(t, ctx, db, tenantID, removed, ivPS.Add(10*24*time.Hour))

	got, err := store.Get(ctx, tenantID, sub.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got.Items) != 1 || got.Items[0].ID != sub.Items[0].ID {
		t.Errorf("live items = %+v, want only %s", got.Items, sub.Items[0].ID)
	}
	if _, err := store.GetItem(ctx, tenantID, removed); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("GetItem of the removed item = %v, want ErrNotFound", err)
	}
	if _, err := schedulePending(ctx, store, tenantID, removed, planC.ID, ivPE); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("plan change on the removed item = %v, want ErrNotFound", err)
	}
}
