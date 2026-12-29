package migrate

import (
	"context"
	"testing"
)

// subscriptionCodeVersion is
// 00329_drop_subscription_code_and_line_pricing_mode.sql.
const subscriptionCodeVersion = 329

// The Down gives every subscription, in both modes, its id as its code, with
// the unique constraint back, so the release before can run on it. The Up
// then runs again.
func TestDropSubscriptionCode_DownFillsItWithTheID(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_drop_subscription_code")
	ctx := context.Background()
	if err := up(ctx, dsn, filesBefore(t, subscriptionCodeVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, `
INSERT INTO tenants (id, name, status) VALUES ('ten_c', 'Code', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_c', 'ten_c', 'c', 'C');
INSERT INTO plans (id, tenant_id, code, name, currency) VALUES ('pln_c', 'ten_c', 'c', 'C', 'USD');
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, plan_id) VALUES
 ('sub_live', 'ten_c', 'acme-pro', 'C', 'cus_c', 'active', 'pln_c');
SELECT set_config('app.livemode', 'off', true);
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, plan_id) VALUES
 ('sub_test', 'ten_c', 'sub_test', 'C', 'cus_c', 'canceled', 'pln_c');`)

	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("Up: %v", err)
	}
	if columnExists(t, db, "subscriptions", "code") || columnExists(t, db, "invoice_line_items", "pricing_mode") {
		t.Error("a column is still there after the Up")
	}

	if _, err := down(ctx, dsn, migrationFiles(), subscriptionCodeVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if got := onePlanScalar[int](t, db, `SELECT count(*) FROM subscriptions WHERE code = id`); got != 2 {
		t.Errorf("%d subscriptions have their id as their code after the Down, want 2", got)
	}
	if !indexValid(t, db, "subscriptions_tenant_id_livemode_code_key") || !columnExists(t, db, "invoice_line_items", "pricing_mode") {
		t.Error("after the Down, want the unique constraint on code and the pricing_mode column back")
	}
	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}
