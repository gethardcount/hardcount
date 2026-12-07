package migrate

import (
	"context"
	"strings"
	"testing"
)

// oneActivePerCustomerVersion is 00282_one_active_subscription_per_customer.sql;
// 00283 builds the unique index and 00284 drops 00263's plain one.
const oneActivePerCustomerVersion = 282

// The upgrade stops while a customer has two active subscriptions, names the
// customer and both subscriptions, and changes nothing; the note's query lists
// the same customer. Once the operator has canceled one, it runs, and the
// index then refuses a second active subscription. Down changes nothing and
// Up runs again.
func TestOneActiveSubscriptionPerCustomer_StopsWhileACustomerHasTwo(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_one_active_subscription")
	ctx := context.Background()
	files := filesBefore(t, oneActivePerCustomerVersion+3)
	if err := up(ctx, dsn, filesBefore(t, oneActivePerCustomerVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, `
INSERT INTO tenants (id, name, status) VALUES ('ten_o', 'One', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES
 ('cus_two', 'ten_o', 'tara', 'Tara'), ('cus_one', 'ten_o', 'omar', 'Omar');
INSERT INTO plans (id, tenant_id, code, name, currency) VALUES
 ('pln_a', 'ten_o', 'a', 'A', 'USD'), ('pln_b', 'ten_o', 'b', 'B', 'USD');
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, plan_id, canceled_at,
                           started_at, current_billing_period_start, current_billing_period_end, next_billing_at) VALUES
 ('sub_ta', 'ten_o', 'tara-a', 'S', 'cus_two', 'active', 'pln_a', NULL, '2026-11-01Z', '2026-12-01Z', '2027-01-01Z', '2027-01-01Z'),
 ('sub_tb', 'ten_o', 'tara-b', 'S', 'cus_two', 'active', 'pln_b', NULL, '2026-11-01Z', '2026-12-01Z', '2027-01-01Z', '2027-01-01Z'),
 ('sub_oa', 'ten_o', 'omar-a', 'S', 'cus_one', 'active', 'pln_a', NULL, '2026-11-01Z', '2026-12-01Z', '2027-01-01Z', '2027-01-01Z'),
 ('sub_ob', 'ten_o', 'omar-b', 'S', 'cus_one', 'canceled', 'pln_b', '2026-11-20Z', '2026-11-01Z', '2026-11-01Z', '2026-12-01Z', '2026-12-01Z');`)

	listed := noteBlock(t, "00282", "**Before you upgrade, run this query,**")
	if got := onePlanScalar[string](t, db, `SELECT string_agg(external_id || ': ' || active_subscriptions, '; ') FROM (`+listed+`) n`); got != "tara: tara-a, tara-b" {
		t.Errorf("the note's query lists %q, want tara: tara-a, tara-b", got)
	}

	err := up(ctx, dsn, files)
	if err == nil {
		t.Fatal("Up ran with a customer on two active subscriptions")
	}
	want := "customer tara (cus_two): subscription tara-a (sub_ta) on plan a, subscription tara-b (sub_tb) on plan b"
	if !strings.Contains(err.Error(), want) {
		t.Errorf("Up's error does not name %q:\n%v", want, err)
	}
	if strings.Contains(err.Error(), "omar") {
		t.Errorf("Up's error names a customer with one active subscription:\n%v", err)
	}

	// The operator cancels one on v0.12.0.
	execBypass(t, db, `UPDATE subscriptions SET status = 'canceled', canceled_at = now() WHERE id = 'sub_tb';`)
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up with one active subscription each: %v", err)
	}
	second := `INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, plan_id,
		started_at, current_billing_period_start, current_billing_period_end, next_billing_at)
		VALUES ('sub_x', 'ten_o', 'omar-b2', 'S', 'cus_one', 'active', 'pln_b', now(), now(), now() + interval '1 month', now() + interval '1 month')`
	if got := onePlanRefusedBy(t, db, second); got != "idx_subscriptions_one_active_per_customer" {
		t.Errorf("a second active subscription was refused by %q, want idx_subscriptions_one_active_per_customer", got)
	}
	if tableExists(t, db, "public.idx_subscriptions_customer_active") {
		t.Error("00263's index is still there")
	}

	if _, err := down(ctx, dsn, files, oneActivePerCustomerVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if got := onePlanRefusedBy(t, db, second); got != "" {
		t.Errorf("after Down a second active subscription was refused by %q", got)
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}
