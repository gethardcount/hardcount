package migrate

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/api"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
)

// removeItemQuantityVersion is 00258_remove_item_quantity.sql.
const removeItemQuantityVersion = 258

// TestRemoveItemQuantity_UpAndDown: an item and its billing interval that an
// earlier release stored with quantity 3 keep every other column through
// 00258, which drops both quantity columns and the item's CHECK and writes no
// other row. The Down brings the columns and the CHECK back, every row at 1.
// After the Up runs again, the real engine closes the subscription's period
// with one base-fee line at the plan's base amount.
//
// The subscription is made by the app on the current schema; the Down then
// brings the columns back, and raw SQL sets the quantity 3 that no release
// writes any more.
func TestRemoveItemQuantity_UpAndDown(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_remove_item_quantity")
	ctx := context.Background()
	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("Up: %v", err)
	}

	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	clk := clock.NewFake(start)
	pdb := postgres.NewDB(db, 30*time.Second)
	srv := api.NewServer(pdb, clk, nil)
	const tenantID = "ten_riq"
	if err := deadContractExec(ctx, db, `INSERT INTO tenants (id, name, status) VALUES ('ten_riq', 'Remove item quantity', 'active')`); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	at := func(instant time.Time) context.Context {
		return postgres.WithLivemode(clock.WithEffectiveNow(ctx, instant), true)
	}
	cust, err := customer.NewPostgresStore(pdb).Create(at(start), tenantID, domain.Customer{ExternalID: "riq", DisplayName: "RIQ"})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	plan, _, err := pricing.NewService(pricing.NewPostgresStore(pdb)).CreatePlan(at(start), tenantID, pricing.CreatePlanInput{
		Code: "team", Name: "Team", Currency: "USD", BillingInterval: domain.BillingMonthly,
		BaseAmountCents: 3000, BaseBillTiming: domain.BillInArrears,
	})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	sub, err := srv.SubscriptionSvc.Create(at(start), tenantID, subscription.CreateInput{
		Code: "riq", DisplayName: "RIQ", CustomerID: cust.ID, Items: []subscription.CreateItemInput{{PlanID: plan.ID}},
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}

	if _, err := down(ctx, dsn, migrationFiles(), removeItemQuantityVersion-1); err != nil {
		t.Fatalf("Down to %d: %v", removeItemQuantityVersion-1, err)
	}
	for _, q := range []string{`UPDATE subscription_items SET quantity = 3`, `UPDATE billing_intervals SET quantity = 3`} {
		if err := deadContractExec(ctx, db, q); err != nil {
			t.Fatalf("store quantity 3: %v", err)
		}
	}
	// One line per row, every column but the quantity.
	const items = `SELECT string_agg((to_jsonb(r) - 'quantity')::text, E'\n' ORDER BY r.id) FROM subscription_items r`
	const intervals = `SELECT string_agg((to_jsonb(r) - 'quantity')::text, E'\n' ORDER BY r.id) FROM billing_intervals r`
	const written = `SELECT (SELECT count(*) FROM audit_log) + (SELECT count(*) FROM webhook_outbox) + (SELECT count(*) FROM invoices)`
	itemsBefore := noDraftScalar[string](t, db, items)
	intervalsBefore := noDraftScalar[string](t, db, intervals)
	writtenBefore := noDraftScalar[int](t, db, written)
	if n := noDraftScalar[int](t, db, `SELECT (SELECT count(*) FROM subscription_items WHERE quantity = 3) + (SELECT count(*) FROM billing_intervals WHERE quantity = 3)`); n != 2 {
		t.Fatalf("before the Up, %d rows hold quantity 3, want the item and its interval", n)
	}

	if err := up(ctx, dsn, filesBefore(t, removeItemQuantityVersion+1)); err != nil {
		t.Fatalf("Up: %v", err)
	}
	if got := noDraftScalar[string](t, db, items); got != itemsBefore {
		t.Errorf("the Up changed an item:\nbefore %s\nafter  %s", itemsBefore, got)
	}
	if got := noDraftScalar[string](t, db, intervals); got != intervalsBefore {
		t.Errorf("the Up changed a billing interval:\nbefore %s\nafter  %s", intervalsBefore, got)
	}
	if got := noDraftScalar[int](t, db, written); got != writtenBefore {
		t.Errorf("the Up wrote %d audit, outbox or invoice rows, want none", got-writtenBefore)
	}
	for _, table := range []string{"subscription_items", "billing_intervals"} {
		if columnExists(t, db, table, "quantity") {
			t.Errorf("after the Up, %s.quantity still exists", table)
		}
	}
	const check = `SELECT count(*) FROM pg_constraint WHERE conname = 'subscription_items_quantity_check'`
	if n := noDraftScalar[int](t, db, check); n != 0 {
		t.Error("after the Up, subscription_items_quantity_check still exists")
	}

	if _, err := down(ctx, dsn, migrationFiles(), removeItemQuantityVersion-1); err != nil {
		t.Fatalf("Down to %d: %v", removeItemQuantityVersion-1, err)
	}
	const ones = `SELECT string_agg(q::text, ' ') FROM (SELECT quantity AS q FROM subscription_items UNION ALL SELECT quantity FROM billing_intervals) r`
	if got := noDraftScalar[string](t, db, ones); got != "1 1" {
		t.Errorf("after the Down, the item and its interval hold quantities %q, want \"1 1\"", got)
	}
	if got := refusedBy(t, db, `UPDATE subscription_items SET quantity = 0`); got != "subscription_items_quantity_check" {
		t.Errorf("after the Down, quantity 0: refused by %q, want subscription_items_quantity_check", got)
	}

	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	closeAt := sub.CurrentBillingPeriodEnd.Add(time.Hour)
	clk.Set(closeAt)
	if n, err := srv.BillingEngine.BillDueNow(at(closeAt), tenantID, sub.ID); err != nil || n != 1 {
		t.Fatalf("close the period: %d invoices, %v; want 1", n, err)
	}
	// The subscription's id is the app's own, so it goes into the query as is.
	got := noDraftScalar[string](t, db, `SELECT string_agg(concat_ws(' | ', l.line_type, l.description, l.quantity, l.unit_amount_cents, l.amount_cents), E'\n' ORDER BY l.id)
		FROM invoice_line_items l JOIN invoices i ON i.id = l.invoice_id WHERE i.subscription_id = '`+sub.ID+`'`)
	if want := "base_fee | Team - base fee | 1 | 3000 | 3000"; got != want {
		t.Errorf("the close after the upgrade billed:\n%s\nwant:\n%s", got, want)
	}
}
