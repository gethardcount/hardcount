package subscription

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestIntervals_FreshDatabaseNeedsNoBackfill is why the boot-time
// billing-interval backfill was deleted (#1364). Hardcount 0.9.0 does not take
// over a 0.8.x database, so every database starts from the goose baseline,
// after the ADR-101 dual-write shipped. On such a database every writer that
// gives a subscription a billable plan writes its interval in the same
// transaction, so there is nothing to reconstruct.
//
// The test drives every interval writer on an empty database, then checks
// the table: every subscription has an interval, every active one has
// exactly one open one, and a canceled one has none.
//
// Mutation check: drop the intervalOpen call in createInTx, or the
// intervalChangePlan call in ApplyDuePlanChange, and this fails.
func TestIntervals_FreshDatabaseNeedsNoBackfill(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "IV Fresh")
	cust := ivCustomer(t, db, ctx, tenantID, "cus_iv_fresh")
	planA := ivPlan(t, db, ctx, tenantID, "iv-fresh-a", 1000)
	planC := ivPlan(t, db, ctx, tenantID, "iv-fresh-c", 3000)
	store := NewPostgresStore(db)
	at := func(d time.Duration) context.Context { return clock.WithEffectiveNow(ctx, ivPS.Add(d)) }
	day := 24 * time.Hour

	// An active subscription that goes through every plan writer: create,
	// and the apply of a scheduled plan change at the period end.
	active := ivActiveSub(t, store, ctx, tenantID, cust, "sub-fresh-active", planA.ID)
	if _, err := schedulePending(ctx, store, tenantID, active.ID, planC.ID, ivPE); err != nil {
		t.Fatalf("schedule plan change: %v", err)
	}
	if _, err := store.ApplyDuePlanChange(ctx, tenantID, active.ID, ivPE, ivPE); err != nil {
		t.Fatalf("apply scheduled plan change: %v", err)
	}

	// An active subscription canceled mid-period.
	canceled := ivActiveSub(t, store, ctx, tenantID, cust, "sub-fresh-canceled", planA.ID)
	if _, err := cancelNow(at(12*day), store, tenantID, canceled.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(ctx, `
		SELECT s.id, s.status,
		       (SELECT count(*) FROM billing_intervals bi WHERE bi.subscription_id = s.id),
		       (SELECT count(*) FROM billing_intervals bi WHERE bi.subscription_id = s.id AND bi.ends_at IS NULL)
		FROM subscriptions s
		ORDER BY s.created_at, s.id`)
	if err != nil {
		t.Fatalf("read subscriptions: %v", err)
	}
	defer func() { _ = rows.Close() }()
	subs := 0
	for rows.Next() {
		var subID, status string
		var total, open int
		if err := rows.Scan(&subID, &status, &total, &open); err != nil {
			t.Fatalf("scan: %v", err)
		}
		subs++
		switch {
		case total == 0:
			t.Errorf("subscription %s (%s) has a billable plan but no interval: a fresh database would need a backfill", subID, status)
		case status == string(domain.SubscriptionActive) && open != 1:
			t.Errorf("active subscription %s has %d open intervals, want 1", subID, open)
		case status != string(domain.SubscriptionActive) && open != 0:
			t.Errorf("%s subscription %s has %d open intervals, want 0", status, subID, open)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if subs != 2 {
		t.Fatalf("read %d subscriptions, want 2 (the fixture changed; recount)", subs)
	}
}
