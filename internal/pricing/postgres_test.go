package pricing_test

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
)

func TestPostgresStore_Meters(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := pricing.NewPostgresStore(db)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Test")

	meter, err := store.CreateMeter(ctx, tenantID, domain.Meter{
		EventName: "api_calls", Name: "API Calls", Unit: "calls",
	}, nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	got, err := store.GetMeter(ctx, tenantID, meter.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.EventName != "api_calls" {
		t.Errorf("event_name: got %q", got.EventName)
	}

	// Unique key per tenant
	_, err = store.CreateMeter(ctx, tenantID, domain.Meter{
		EventName: "api_calls", Name: "Dup", Unit: "x",
	}, nil)
	if err == nil {
		t.Fatal("expected unique violation for duplicate meter key")
	}

	// List
	meters, total, err := store.ListMetersPage(ctx, tenantID, 10, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(meters) != 1 || total != 1 {
		t.Errorf("list: got %d of %d, want 1 of 1", len(meters), total)
	}

	// RLS: different tenant can't see it
	tenant2 := testutil.CreateTestTenant(t, db, "Other")
	_, err = store.GetMeter(ctx, tenant2, meter.ID)
	if err != errs.ErrNotFound {
		t.Errorf("RLS: tenant2 should not see tenant1 meter, got %v", err)
	}
}

func TestPostgresStore_Plans(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := pricing.NewPostgresStore(db)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Test")

	plan, err := store.CreatePlan(ctx, tenantID, domain.Plan{
		Code: "pro", Name: "Pro Plan", Currency: "USD",
		Status: domain.PlanActive,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := store.GetPlan(ctx, tenantID, plan.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Code != "pro" || got.Name != "Pro Plan" {
		t.Errorf("got %+v", got)
	}

	updated, err := store.UpdatePlan(ctx, tenantID, plan.ID, func(locked domain.Plan) (domain.Plan, error) {
		locked.Name = "Pro Plus"
		return locked, nil
	}, nil)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Name != "Pro Plus" {
		t.Errorf("updated: got %+v", updated)
	}
	if _, err := store.UpdatePlan(ctx, tenantID, "hc_pln_missing", func(p domain.Plan) (domain.Plan, error) { return p, nil }, nil); err != errs.ErrNotFound {
		t.Errorf("unknown plan: got %v, want ErrNotFound", err)
	}
}

// TestPostgresStore_PlanPrices: a plan's prices round-trip with their
// rates and labels, list in creation order, resolve in claim order (the
// most labels first), and are invisible to another tenant, with no tenant
// filter in the query: row-level security filters them.
func TestPostgresStore_PlanPrices(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := pricing.NewPostgresStore(db)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Prices")
	other := testutil.CreateTestTenant(t, db, "Other")

	meter, err := store.CreateMeter(ctx, tenantID, domain.Meter{EventName: "tokens", Name: "Tokens", Unit: "tokens"}, nil)
	if err != nil {
		t.Fatalf("meter: %v", err)
	}
	shapes := []pricing.PriceChange{
		{Op: pricing.PriceAdd, MeterID: meter.ID, Shape: domain.PriceShape{UnitAmountCents: decimal.RequireFromString("0.0003")}},
		{Op: pricing.PriceAdd, MeterID: meter.ID, Match: map[string]string{"model": "a"}, Shape: domain.PriceShape{UnitAmountCents: decimal.NewFromInt(2)}},
		{Op: pricing.PriceAdd, MeterID: meter.ID, Match: map[string]string{"model": "a", "token_type": "input"}, Shape: domain.PriceShape{UnitAmountCents: decimal.RequireFromString("0.2")}},
	}
	plan, prices, err := store.CreatePlanWithPrices(ctx, tenantID, domain.Plan{
		Code: "pro", Name: "Pro", Currency: "USD", Status: domain.PlanActive,
	}, shapes, nil)
	if err != nil {
		t.Fatalf("create plan with prices: %v", err)
	}
	if len(prices) != 3 {
		t.Fatalf("prices = %d, want 3", len(prices))
	}

	listed, err := store.ListPrices(ctx, tenantID, []string{plan.ID})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	got := listed[plan.ID]
	if len(got) != 3 || got[0].ID != prices[0].ID || got[1].ID != prices[1].ID || got[2].ID != prices[2].ID {
		t.Fatalf("listed %+v, want the three in creation order", got)
	}
	if !got[0].UnitAmountCents.Equal(decimal.RequireFromString("0.0003")) || len(got[0].DimensionMatch) != 0 {
		t.Errorf("first price = %+v", got[0])
	}
	if !got[2].UnitAmountCents.Equal(decimal.RequireFromString("0.2")) || got[2].DimensionMatch["token_type"] != "input" {
		t.Errorf("third price = %+v", got[2])
	}

	now := time.Now().UTC()
	pp, err := store.PlanPricesFrom(ctx, tenantID, plan.ID, now, now)
	if err != nil {
		t.Fatalf("prices at: %v", err)
	}
	at := pp.AtPin
	if len(at) != 3 || at[0].ID != prices[2].ID || at[1].ID != prices[1].ID || at[2].ID != prices[0].ID {
		t.Errorf("claim order = %v, want the 2-label price, the 1-label price, then {}", at)
	}

	// Row-level security: the other tenant reads no row of either table,
	// with no tenant filter in the query.
	tx, err := db.BeginTx(ctx, postgres.TxTenant, other)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	for _, table := range []string{"plan_prices", "plan_price_versions"} {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if n != 0 {
			t.Errorf("tenant B sees %d rows of %s", n, table)
		}
	}
	if byPlan, err := store.ListPrices(ctx, other, []string{plan.ID}); err != nil || len(byPlan[plan.ID]) != 0 {
		t.Errorf("tenant B lists %v, %v; want nothing", byPlan, err)
	}
}

// Two writes give the default role to two plans of one mode at once. The
// second one's clear cannot see the first one's plan, which has not
// committed, so the unique index refuses its write when the first commits,
// and the store answers concurrent_change, not a 500 that idempotency would
// keep. An open transaction stands in for the first write.
func TestPostgresStore_DefaultRoleRace(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := pricing.NewPostgresStore(db)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Test")
	var plans []domain.Plan
	for _, code := range []string{"a", "b"} {
		p, err := store.CreatePlan(ctx, tenantID, domain.Plan{Code: code, Name: code, Currency: "USD", Status: domain.PlanActive})
		if err != nil {
			t.Fatalf("create %s: %v", code, err)
		}
		plans = append(plans, p)
	}

	first, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(first)
	if _, err := first.ExecContext(ctx, `UPDATE plans SET default_for_new_customers = true WHERE id = $1`, plans[0].ID); err != nil {
		t.Fatalf("first write: %v", err)
	}
	second := make(chan error, 1)
	go func() {
		_, err := store.UpdatePlan(ctx, tenantID, plans[1].ID, func(p domain.Plan) (domain.Plan, error) {
			p.DefaultForNewCustomers = true
			return p, nil
		}, nil)
		second <- err
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var n int
		if err := db.Pool.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock' AND query LIKE '%UPDATE plans SET name%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the second write never waited on the first")
		}
	}
	if err := first.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-second; errs.Code(err) != "concurrent_change" {
		t.Errorf("second write: %v, want concurrent_change", err)
	}
}
