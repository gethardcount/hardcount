package subscription

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// ADR-101 integration tests: every writer that changes the plan a
// subscription bills writes its billing interval in the same tx, and the
// table's constraints turn writer bugs into loud tx failures. Real Postgres —
// the exclusion constraints and the set_livemode/RLS plumbing ARE the
// subject.

var (
	ivPS = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	ivPE = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
)

type ivRead struct {
	planID   string
	startsAt time.Time
	endsAt   *time.Time
	source   string
}

func readSubIntervals(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, subID string) []ivRead {
	t.Helper()
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `
		SELECT plan_id, starts_at, ends_at, source
		FROM billing_intervals WHERE subscription_id = $1 ORDER BY starts_at, created_at`, subID)
	if err != nil {
		t.Fatalf("read intervals: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ivRead
	for rows.Next() {
		var r ivRead
		if err := rows.Scan(&r.planID, &r.startsAt, &r.endsAt, &r.source); err != nil {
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

func ivActiveSub(t *testing.T, store *PostgresStore, ctx context.Context, tenantID, custID, code, planID string) domain.Subscription {
	t.Helper()
	// Pin the create to the period start, matching the fixture period.
	sub, err := store.Create(clock.WithEffectiveNow(ctx, ivPS), tenantID, domain.Subscription{
		Code: code, DisplayName: code, CustomerID: custID,
		Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
		StartedAt:                 &ivPS,
		CurrentBillingPeriodStart: &ivPS,
		CurrentBillingPeriodEnd:   &ivPE,
		NextBillingAt:             &ivPE,
		PlanID:                    planID,
	})
	if err != nil {
		t.Fatalf("create sub %s: %v", code, err)
	}
	return sub
}

// A create opens the subscription's one interval, on its plan, at the
// period start.
func TestIntervals_CreateOpensTheInterval(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "IV Create")
	cust := ivCustomer(t, db, ctx, tenantID, "cus_iv_create")
	planA := ivPlan(t, db, ctx, tenantID, "iv-create-a", 1000)
	store := NewPostgresStore(db)

	sub := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-create", planA.ID)

	ivs := readSubIntervals(t, db, ctx, tenantID, sub.ID)
	if len(ivs) != 1 {
		t.Fatalf("want 1 interval, got %d", len(ivs))
	}
	if iv := ivs[0]; !iv.startsAt.Equal(ivPS) || iv.endsAt != nil || iv.source != "create" || iv.planID != planA.ID {
		t.Errorf("unexpected interval %+v, want [ivPS, open) on %s from create", iv, planA.ID)
	}
}

// TestIntervals_ScheduledPlanApply: the boundary apply of a scheduled plan
// change ends the subscription's open interval at the gate and opens its
// successor on the new plan. An apply at an instant before the open interval
// starts is a writer bug: it fails, and nothing is written.
func TestIntervals_ScheduledPlanApply(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "IV Scheduled")
	cust := ivCustomer(t, db, ctx, tenantID, "cus_iv_sch")
	planA := ivPlan(t, db, ctx, tenantID, "iv-sch-a", 1000)
	planB := ivPlan(t, db, ctx, tenantID, "iv-sch-b", 2000)
	store := NewPostgresStore(db)
	sub := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-sch", planA.ID)

	if _, err := schedulePending(ctx, store, tenantID, sub.ID, planB.ID, ivPE); err != nil {
		t.Fatalf("schedule: %v", err)
	}
	applied, err := store.ApplyDuePlanChange(ctx, tenantID, sub.ID, ivPE, ivPE)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if applied.OldPlanID != planA.ID || applied.Subscription.PlanID != planB.ID || applied.Subscription.PendingPlanID != "" {
		t.Errorf("apply = left %q, now on %q pending %q; want left %s, on %s, nothing pending",
			applied.OldPlanID, applied.Subscription.PlanID, applied.Subscription.PendingPlanID, planA.ID, planB.ID)
	}
	ivs := readSubIntervals(t, db, ctx, tenantID, sub.ID)
	if len(ivs) != 2 ||
		ivs[0].planID != planA.ID || !ivs[0].startsAt.Equal(ivPS) || !ivEndEq(ivs[0].endsAt, ivPE) ||
		ivs[1].planID != planB.ID || !ivs[1].startsAt.Equal(ivPE) || ivs[1].endsAt != nil || ivs[1].source != "plan_scheduled" {
		t.Fatalf("intervals after the apply: %+v, want [A ivPS..ivPE) then [B ivPE..open, plan_scheduled]", ivs)
	}

	// A change due before the open interval starts: the apply refuses it.
	early := ivPS.Add(10 * 24 * time.Hour)
	if _, err := schedulePending(ctx, store, tenantID, sub.ID, planA.ID, early); err != nil {
		t.Fatalf("schedule early: %v", err)
	}
	if _, err := store.ApplyDuePlanChange(ctx, tenantID, sub.ID, early, early); err == nil {
		t.Fatal("apply at an instant before the open interval: no error, want the writer to refuse it")
	}
	if got := readSubIntervals(t, db, ctx, tenantID, sub.ID); len(got) != 2 {
		t.Fatalf("intervals after the refused apply: %+v, want the two above unchanged", got)
	}
	if got, err := store.Get(ctx, tenantID, sub.ID); err != nil || got.PlanID != planB.ID || got.PendingPlanID != planA.ID {
		t.Fatalf("after the refused apply: %v, plan %q pending %q; want %s with %s still pending", err, got.PlanID, got.PendingPlanID, planB.ID, planA.ID)
	}
}

func TestIntervals_CancelSealsTheOpenInterval(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "IV Cancel")
	cust := ivCustomer(t, db, ctx, tenantID, "cus_iv_cxl")
	planA := ivPlan(t, db, ctx, tenantID, "iv-cxl-a", 1000)
	store := NewPostgresStore(db)

	// Immediate mid-period cancel: the open interval seals at the cancel
	// instant.
	sub := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-cxl1", planA.ID)
	at := ivPS.Add(15 * 24 * time.Hour)
	if _, err := cancelNow(clock.WithEffectiveNow(ctx, at), store, tenantID, sub.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if ivs := readSubIntervals(t, db, ctx, tenantID, sub.ID); len(ivs) != 1 || !ivEndEq(ivs[0].endsAt, at) {
		t.Fatalf("immediate cancel must seal the interval at %s: %+v", at, ivs)
	}

	// Cancel firing past the period end caps at the period end.
	sub2 := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-cxl2", planA.ID)
	late := ivPE.Add(48 * time.Hour)
	if _, err := cancelNow(clock.WithEffectiveNow(ctx, late), store, tenantID, sub2.ID); err != nil {
		t.Fatalf("late cancel: %v", err)
	}
	ivs := readSubIntervals(t, db, ctx, tenantID, sub2.ID)
	if len(ivs) != 1 || !ivEndEq(ivs[0].endsAt, ivPE) {
		t.Fatalf("late cancel must cap the seal at period end %s: %+v", ivPE, ivs)
	}

	// A backdated fire (ADR-097 contracted-instant shape) predating the
	// open zero-widths the interval instead of minting a negative range.
	sub3 := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-cxl3", planA.ID)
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
	ivs = readSubIntervals(t, db, ctx, tenantID, sub3.ID)
	if len(ivs) != 1 || !ivEndEq(ivs[0].endsAt, ivs[0].startsAt) {
		t.Fatalf("backdated cancel must zero-width the interval: %+v", ivs)
	}
}

// TestIntervals_ConstraintsRejectWriterBugs: the database refuses the rows a
// writer bug would leave, per subscription: two rows of one subscription
// that overlap (billing_intervals_no_overlap), two open rows of one
// subscription (billing_intervals_one_open), and a range that ends before
// it starts (billing_intervals_range_check). Rows of two subscriptions may
// overlap. The bad rows are inserted with raw SQL: no production writer makes
// these shapes, which is the point.
func TestIntervals_ConstraintsRejectWriterBugs(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "IV Constraints")
	cust := ivCustomer(t, db, ctx, tenantID, "cus_iv_con")
	cust2 := ivCustomer(t, db, ctx, tenantID, "cus_iv_con2")
	planA := ivPlan(t, db, ctx, tenantID, "iv-con-a", 1000)
	store := NewPostgresStore(db)
	sub := ivActiveSub(t, store, ctx, tenantID, cust, "sub-iv-con", planA.ID)
	other := ivActiveSub(t, store, ctx, tenantID, cust2, "sub-iv-con-other", planA.ID)

	insert := func(subID string, start time.Time, end *time.Time) string {
		t.Helper()
		tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer postgres.Rollback(tx)
		_, err = tx.ExecContext(ctx, `INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, ends_at, source)
			VALUES ($1,$2,$3,$4,$5,'test')`, tenantID, subID, planA.ID, start, end)
		if err == nil {
			if err := tx.Commit(); err != nil {
				t.Fatalf("commit: %v", err)
			}
			return ""
		}
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.ConstraintName == "" {
			t.Fatalf("insert: %v, want a constraint violation or success", err)
		}
		return pg.ConstraintName
	}
	at := func(h int) *time.Time { v := ivPS.Add(time.Duration(h) * time.Hour); return &v }

	// A closed row that overlaps the subscription's open row.
	if got := insert(sub.ID, *at(1), at(2)); got != "billing_intervals_no_overlap" {
		t.Errorf("overlapping row of one subscription: refused by %q, want billing_intervals_no_overlap", got)
	}
	// A second open row. Every open row reaches infinity, so a second one
	// overlaps the first unless it is empty: one starting at infinity is the
	// shape only billing_intervals_one_open refuses.
	if got := insertInfinityOpen(t, db, ctx, tenantID, sub.ID, planA.ID); got != "billing_intervals_one_open" {
		t.Errorf("second open row of one subscription: refused by %q, want billing_intervals_one_open", got)
	}
	// Ends before it starts.
	if got := insert(sub.ID, ivPS.Add(-time.Hour), at(-2)); got != "billing_intervals_range_check" {
		t.Errorf("negative range: refused by %q, want billing_intervals_range_check", got)
	}
	// The two subscriptions' open rows cover the same time and both stand:
	// the constraints hold per subscription.
	for _, id := range []string{sub.ID, other.ID} {
		if ivs := readSubIntervals(t, db, ctx, tenantID, id); len(ivs) != 1 || !ivs[0].startsAt.Equal(ivPS) || ivs[0].endsAt != nil {
			t.Errorf("subscription %s: intervals %+v, want its one open row from ivPS", id, ivs)
		}
	}
}

// insertInfinityOpen inserts an open row of subscription subID that starts
// at 'infinity', and returns the constraint that refused it, or "".
func insertInfinityOpen(t *testing.T, db *postgres.DB, ctx context.Context, tenantID, subID, planID string) string {
	t.Helper()
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	_, err = tx.ExecContext(ctx, `INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, source)
		VALUES ($1,$2,$3,'infinity','test')`, tenantID, subID, planID)
	if err == nil {
		return ""
	}
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		t.Fatalf("insert: %v, want a constraint violation", err)
	}
	return pg.ConstraintName
}

// schedulePending schedules subID's move to planID at effectiveAt on a
// transaction of its own, with the store write SchedulePlanChange makes
// after its checks.
func schedulePending(ctx context.Context, store *PostgresStore, tenantID, subID, planID string, effectiveAt time.Time) (domain.Subscription, error) {
	var sub domain.Subscription
	err := store.WithTenantTx(ctx, tenantID, func(tx *sql.Tx) error {
		var err error
		sub, err = store.SetPendingPlanTx(ctx, tx, tenantID, subID, planID, effectiveAt)
		return err
	})
	return sub, err
}
