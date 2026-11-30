package migrate

import (
	"context"
	"testing"
)

// removeBillingThresholdsVersion is 00259_remove_billing_thresholds.sql.
const removeBillingThresholdsVersion = 259

// removeBillingThresholdsSeed is the schema before 00259, written by hand: no
// release can set a threshold any more. One account has a customer and three
// subscriptions: sub_amount with an amount threshold, sub_item with an item
// threshold only, sub_none with none. sub_amount has a paid threshold invoice
// in its period and the period's own invoice; sub_item has a voided threshold
// invoice. The webhook endpoints list: the threshold event among others, the
// event alone, the event alone on an endpoint already deleted, a family and
// every event.
const removeBillingThresholdsSeed = `
INSERT INTO tenants (id, name) VALUES ('ten_rbt', 'Remove billing thresholds');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_rbt', 'ten_rbt', 'rbt', 'RBT');
INSERT INTO plans (id, tenant_id, code, name, currency, billing_interval, status) VALUES ('pln_rbt', 'ten_rbt', 'rbt', 'RBT', 'USD', 'monthly', 'active');
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, billing_threshold_amount_gte) VALUES
	('sub_amount', 'ten_rbt', 'amount', 'Amount', 'cus_rbt', 'active', 5000),
	('sub_item', 'ten_rbt', 'item', 'Item', 'cus_rbt', 'active', NULL),
	('sub_none', 'ten_rbt', 'none', 'None', 'cus_rbt', 'active', NULL);
INSERT INTO subscription_items (id, tenant_id, subscription_id, plan_id) VALUES
	('si_amount', 'ten_rbt', 'sub_amount', 'pln_rbt'),
	('si_item', 'ten_rbt', 'sub_item', 'pln_rbt'),
	('si_none', 'ten_rbt', 'sub_none', 'pln_rbt');
INSERT INTO subscription_item_thresholds (subscription_id, subscription_item_id, tenant_id, usage_gte) VALUES
	('sub_item', 'si_item', 'ten_rbt', 1000);
INSERT INTO invoices (id, tenant_id, customer_id, subscription_id, invoice_number, status, payment_status, currency,
		subtotal_cents, total_amount_cents, amount_due_cents, amount_paid_cents, billing_period_start, billing_period_end, billing_reason) VALUES
	('inv_threshold', 'ten_rbt', 'cus_rbt', 'sub_amount', 'RBT-1', 'paid', 'succeeded', 'USD', 5100, 5100, 0, 5100,
		'2026-11-01T00:00:00Z', '2026-11-10T00:00:00Z', 'threshold'),
	('inv_cycle', 'ten_rbt', 'cus_rbt', 'sub_amount', 'RBT-2', 'finalized', 'pending', 'USD', 900, 900, 900, 0,
		'2026-10-01T00:00:00Z', '2026-11-01T00:00:00Z', 'subscription_cycle'),
	('inv_voided', 'ten_rbt', 'cus_rbt', 'sub_item', 'RBT-3', 'voided', 'pending', 'USD', 700, 700, 700, 0,
		'2026-11-01T00:00:00Z', '2026-11-08T00:00:00Z', 'threshold');
INSERT INTO webhook_endpoints (id, tenant_id, url, secret_encrypted, secret_last4, events, active, deleted_at) VALUES
	('whe_mixed', 'ten_rbt', 'https://example.test/mixed', 'x', 'xxxx', '["subscription.created", "subscription.threshold_crossed", "invoice.paid"]', true, NULL),
	('whe_one', 'ten_rbt', 'https://example.test/one', 'x', 'xxxx', '["subscription.threshold_crossed"]', true, NULL),
	('whe_gone', 'ten_rbt', 'https://example.test/gone', 'x', 'xxxx', '["subscription.threshold_crossed"]', false, '2026-11-01T00:00:00Z'),
	('whe_family', 'ten_rbt', 'https://example.test/family', 'x', 'xxxx', '["subscription.*"]', true, NULL),
	('whe_all', 'ten_rbt', 'https://example.test/all', 'x', 'xxxx', '["*"]', true, NULL);
`

// TestRemoveBillingThresholds_UpAndDown: 00259 drops the subscription's
// amount threshold with its CHECK and partial index, the item thresholds'
// table with its rows, and the index that allowed one threshold invoice per
// subscription and period start. It changes no invoice, subscription row or
// item, and writes no audit or outbox row. A live webhook endpoint that
// listed only subscription.threshold_crossed is deleted with its list kept;
// every other list loses the name, and an endpoint already deleted is left
// alone. A second threshold invoice for one period start is then accepted.
// The Down puts the column, its CHECK and index, the table with its keys and
// row-level security, and the invoice index back, all empty, and leaves the
// rows as the Up left them; Up runs again.
func TestRemoveBillingThresholds_UpAndDown(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_remove_billing_thresholds")
	ctx := context.Background()
	if err := up(ctx, dsn, filesBefore(t, removeBillingThresholdsVersion)); err != nil {
		t.Fatalf("Up to before %d: %v", removeBillingThresholdsVersion, err)
	}
	if err := deadContractExec(ctx, db, removeBillingThresholdsSeed); err != nil {
		t.Fatalf("seed: %v", err)
	}
	const invoices = `SELECT string_agg(row_to_json(i)::text, E'\n' ORDER BY id) FROM invoices i`
	const subscriptions = `SELECT string_agg(concat_ws(' ', id, status, updated_at), E'\n' ORDER BY id) FROM subscriptions`
	const items = `SELECT string_agg(concat_ws(' ', id, subscription_id, plan_id, updated_at), E'\n' ORDER BY id) FROM subscription_items`
	invoicesBefore := noDraftScalar[string](t, db, invoices)
	subscriptionsBefore := noDraftScalar[string](t, db, subscriptions)
	itemsBefore := noDraftScalar[string](t, db, items)
	const written = `SELECT (SELECT count(*) FROM audit_log) + (SELECT count(*) FROM webhook_outbox)`
	writtenBefore := noDraftScalar[int](t, db, written)

	if err := up(ctx, dsn, filesBefore(t, removeBillingThresholdsVersion+1)); err != nil {
		t.Fatalf("Up: %v", err)
	}

	if columnExists(t, db, "subscriptions", "billing_threshold_amount_gte") {
		t.Error("after Up, subscriptions.billing_threshold_amount_gte still exists")
	}
	const thresholdObjects = `SELECT (SELECT count(*) FROM pg_constraint WHERE conname = 'subscriptions_billing_threshold_amount_gte_check')
		+ (SELECT count(*) FROM pg_class WHERE relname IN ('idx_subscriptions_billing_thresholds_amount',
			'subscription_item_thresholds', 'idx_invoices_threshold_unique_per_cycle'))`
	if n := noDraftScalar[int](t, db, thresholdObjects); n != 0 {
		t.Errorf("after Up, %d of the threshold CHECK, indexes and table are left, want 0", n)
	}
	if got := noDraftScalar[string](t, db, invoices); got != invoicesBefore {
		t.Errorf("Up changed an invoice:\nbefore %s\nafter  %s", invoicesBefore, got)
	}
	if got := noDraftScalar[string](t, db, subscriptions); got != subscriptionsBefore {
		t.Errorf("Up changed a subscription:\nbefore %s\nafter  %s", subscriptionsBefore, got)
	}
	if got := noDraftScalar[string](t, db, items); got != itemsBefore {
		t.Errorf("Up changed an item:\nbefore %s\nafter  %s", itemsBefore, got)
	}
	if got := noDraftScalar[int](t, db, written); got != writtenBefore {
		t.Errorf("Up wrote %d audit or outbox rows, want none", got-writtenBefore)
	}

	const endpoints = `SELECT string_agg(id || ' ' || events::text || ' ' || active || ' ' || (deleted_at IS NOT NULL), E'\n' ORDER BY id)
		FROM webhook_endpoints`
	const wantEndpoints = `whe_all ["*"] true false
whe_family ["subscription.*"] true false
whe_gone ["subscription.threshold_crossed"] false true
whe_mixed ["subscription.created", "invoice.paid"] true false
whe_one ["subscription.threshold_crossed"] false true`
	if got := noDraftScalar[string](t, db, endpoints); got != wantEndpoints {
		t.Errorf("after Up, the webhook endpoints are:\n%s\nwant:\n%s", got, wantEndpoints)
	}

	// The per-cycle index is gone: a second threshold invoice for the same
	// subscription and period start is no longer refused.
	const secondThreshold = `INSERT INTO invoices (id, tenant_id, customer_id, subscription_id, invoice_number, status, payment_status, currency,
			subtotal_cents, total_amount_cents, amount_due_cents, billing_period_start, billing_period_end, billing_reason)
		VALUES ('inv_threshold_2', 'ten_rbt', 'cus_rbt', 'sub_amount', 'RBT-4', 'voided', 'pending', 'USD', 100, 100, 100,
			'2026-11-01T00:00:00Z', '2026-11-12T00:00:00Z', 'threshold')`
	if got := refusedBy(t, db, secondThreshold); got != "" {
		t.Fatalf("after Up, a second threshold invoice for one period start: refused by %q, want accepted", got)
	}
	if err := deadContractExec(ctx, db, `DELETE FROM invoices WHERE id = 'inv_threshold_2'`); err != nil {
		t.Fatalf("remove the second threshold invoice: %v", err)
	}

	if _, err := down(ctx, dsn, migrationFiles(), removeBillingThresholdsVersion-1); err != nil {
		t.Fatalf("Down to %d: %v", removeBillingThresholdsVersion-1, err)
	}
	if !columnExists(t, db, "subscriptions", "billing_threshold_amount_gte") {
		t.Error("after the Down, subscriptions.billing_threshold_amount_gte is missing")
	}
	if n := noDraftScalar[int](t, db, thresholdObjects); n != 4 {
		t.Errorf("after the Down, %d of the CHECK, the two indexes and the table are back, want 4", n)
	}
	if n := noDraftScalar[int](t, db, `SELECT count(*) FROM subscriptions WHERE billing_threshold_amount_gte IS NOT NULL`); n != 0 {
		t.Errorf("after the Down, %d subscriptions carry an amount threshold, want 0: the column comes back empty", n)
	}
	if n := noDraftScalar[int](t, db, `SELECT count(*) FROM subscription_item_thresholds`); n != 0 {
		t.Errorf("after the Down, the item thresholds table has %d rows, want 0", n)
	}
	if got := refusedBy(t, db, `UPDATE subscriptions SET billing_threshold_amount_gte = 0 WHERE id = 'sub_none'`); got != "subscriptions_billing_threshold_amount_gte_check" {
		t.Errorf("after the Down, an amount threshold of 0: refused by %q, want subscriptions_billing_threshold_amount_gte_check", got)
	}
	const itemRow = `INSERT INTO subscription_item_thresholds (subscription_id, subscription_item_id, tenant_id, usage_gte)
		VALUES ('sub_item', 'si_missing', 'ten_rbt', 1)`
	if got := refusedBy(t, db, itemRow); got != "subscription_item_thresholds_subscription_item_id_fkey" {
		t.Errorf("after the Down, an item threshold for an unknown item: refused by %q, want subscription_item_thresholds_subscription_item_id_fkey", got)
	}
	const rls = `SELECT relrowsecurity AND relforcerowsecurity FROM pg_class WHERE relname = 'subscription_item_thresholds'`
	if !noDraftScalar[bool](t, db, rls) {
		t.Error("after the Down, subscription_item_thresholds does not force row-level security")
	}
	if got := refusedBy(t, db, secondThreshold); got != "idx_invoices_threshold_unique_per_cycle" {
		t.Errorf("after the Down, a second threshold invoice for one period start: refused by %q, want idx_invoices_threshold_unique_per_cycle", got)
	}
	if got := noDraftScalar[string](t, db, invoices); got != invoicesBefore {
		t.Errorf("after the Down, the invoices are not as the Up left them:\n%s\nwant:\n%s", got, invoicesBefore)
	}
	if got := noDraftScalar[string](t, db, endpoints); got != wantEndpoints {
		t.Errorf("after the Down, the webhook endpoints are not as the Up left them:\n%s", got)
	}

	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	if columnExists(t, db, "subscriptions", "billing_threshold_amount_gte") {
		t.Error("after the second Up, subscriptions.billing_threshold_amount_gte still exists")
	}
}
