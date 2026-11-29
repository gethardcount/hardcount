package migrate

import (
	"context"
	"strings"
	"testing"
)

// removeItemChangesVersion is 00253_idx_invoices_billing_period_slot.sql,
// the period slot's new index; 00254_remove_item_changes_at_once.sql drops
// the old one and gives the new one its name.
const removeItemChangesVersion = 253

// removeItemChangesSeed is a subscription with one item (its insert writes a
// row of the item-change log) and two invoices for the period [Apr 1, May 1):
// the period's invoice, and a plan-change invoice of a change made at the
// period's start instant, so both carry the same period. Four webhook
// endpoints: one lists an item event among other events, one lists only item
// events, and two name none. A second subscription is active and has lost
// its only item, as a release up to v0.9.3 could leave one.
const removeItemChangesSeed = `
INSERT INTO tenants (id, name) VALUES ('ten_ric', 'Remove item changes');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_ric', 'ten_ric', 'ric', 'RIC');
INSERT INTO plans (id, tenant_id, code, name, currency, billing_interval, status) VALUES ('pln_ric', 'ten_ric', 'ric', 'RIC', 'USD', 'monthly', 'active');
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status) VALUES ('sub_ric', 'ten_ric', 'ric', 'RIC', 'cus_ric', 'active');
INSERT INTO subscription_items (id, tenant_id, subscription_id, plan_id, quantity) VALUES ('si_ric', 'ten_ric', 'sub_ric', 'pln_ric', 1);
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status) VALUES ('sub_ric_empty', 'ten_ric', 'ric-empty', 'RIC empty', 'cus_ric', 'active');
INSERT INTO subscription_items (id, tenant_id, subscription_id, plan_id, quantity) VALUES ('si_ric_gone', 'ten_ric', 'sub_ric_empty', 'pln_ric', 1);
UPDATE subscription_items SET deleted_at = '2026-04-10T00:00:00Z' WHERE id = 'si_ric_gone';
INSERT INTO invoices (id, tenant_id, customer_id, subscription_id, invoice_number, status, payment_status, currency,
		subtotal_cents, total_amount_cents, amount_due_cents, billing_period_start, billing_period_end, billing_reason)
	VALUES ('inv_ric_period', 'ten_ric', 'cus_ric', 'sub_ric', 'RIC-1', 'finalized', 'pending', 'USD', 3000, 3000, 3000,
		'2026-04-01T00:00:00Z', '2026-05-01T00:00:00Z', 'subscription_create');
INSERT INTO invoices (id, tenant_id, customer_id, subscription_id, invoice_number, status, payment_status, currency,
		subtotal_cents, total_amount_cents, amount_due_cents, billing_period_start, billing_period_end, billing_reason,
		source_plan_changed_at, source_subscription_item_id, source_change_type)
	VALUES ('inv_ric_change', 'ten_ric', 'cus_ric', 'sub_ric', 'RIC-2', 'finalized', 'pending', 'USD', 2000, 2000, 2000,
		'2026-04-01T00:00:00Z', '2026-05-01T00:00:00Z', 'subscription_update',
		'2026-04-01T00:00:00Z', 'si_ric', 'plan');
INSERT INTO webhook_endpoints (id, tenant_id, url, secret_encrypted, secret_last4, events) VALUES
	('whe_mixed', 'ten_ric', 'https://example.test/mixed', 'x', 'xxxx', '["subscription.created", "subscription.item.added", "invoice.paid"]'),
	('whe_items', 'ten_ric', 'https://example.test/items', 'x', 'xxxx', '["subscription.item.updated", "subscription.item.removed"]'),
	('whe_family', 'ten_ric', 'https://example.test/family', 'x', 'xxxx', '["subscription.*"]'),
	('whe_pending', 'ten_ric', 'https://example.test/pending', 'x', 'xxxx', '["subscription.pending_change.applied"]');
`

// ricPeriodInvoice is another invoice of sub_ric for [Apr 1, May 1) with the
// given id and billing reason.
func ricPeriodInvoice(id, reason string) string {
	return `INSERT INTO invoices (id, tenant_id, customer_id, subscription_id, invoice_number, status, payment_status, currency,
		subtotal_cents, total_amount_cents, amount_due_cents, billing_period_start, billing_period_end, billing_reason)
	VALUES ('` + id + `', 'ten_ric', 'cus_ric', 'sub_ric', '` + id + `', 'finalized', 'pending', 'USD', 3000, 3000, 3000,
		'2026-04-01T00:00:00Z', '2026-05-01T00:00:00Z', '` + reason + `')`
}

// TestRemoveItemChanges_UpAndDown: after 00253 and 00254 the period's
// invoice and the plan-change invoice for the same period both stand as they
// were, less the source_* columns; the period slot, rebuilt to keep
// plan-change invoices out by billing_reason under its old name, still
// refuses a second invoice for the period and takes no plan-change invoice.
// The item-change log, its trigger and function are gone, and an item write
// no longer touches them. A webhook endpoint that listed only item events is
// deleted with its list kept, and every other list loses the names. The Down
// puts the log, the columns, both old indexes and the old slot back, with no
// rows; the old slot's build fails while a plan-change invoice shares the
// period's slot, and works once it is voided. The Up then runs again.
//
// Mutation: an Up that keeps plan-change invoices in the slot fails the
// build of 00253 on the seed; one that drops the slot leaves the second
// period invoice accepted.
func TestRemoveItemChanges_UpAndDown(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_remove_item_changes")
	ctx := context.Background()
	if err := up(ctx, dsn, filesBefore(t, removeItemChangesVersion)); err != nil {
		t.Fatalf("Up to before %d: %v", removeItemChangesVersion, err)
	}
	if err := deadContractExec(ctx, db, removeItemChangesSeed); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if n := noDraftScalar[int](t, db, `SELECT count(*) FROM subscription_item_changes WHERE subscription_item_id = 'si_ric'`); n != 1 {
		t.Fatalf("before the Up, the item insert wrote %d item-change rows, want 1", n)
	}
	// The columns the Up keeps, of the two invoices it must not change.
	const kept = `SELECT string_agg(concat_ws(' ', id, status, billing_reason, billing_period_start, billing_period_end, total_amount_cents, amount_due_cents, updated_at), E'\n' ORDER BY id)
		FROM invoices WHERE subscription_id = 'sub_ric'`
	keptBefore := noDraftScalar[string](t, db, kept)

	if err := up(ctx, dsn, filesBefore(t, removeItemChangesVersion+2)); err != nil {
		t.Fatalf("Up: %v", err)
	}

	if got := noDraftScalar[string](t, db, kept); got != keptBefore {
		t.Errorf("the Up changed an invoice:\nbefore %s\nafter  %s", keptBefore, got)
	}
	for _, col := range []string{"source_plan_changed_at", "source_subscription_item_id", "source_change_type"} {
		if columnExists(t, db, "invoices", col) {
			t.Errorf("after the Up, invoices.%s still exists", col)
		}
	}
	if indexExists(t, db, "idx_invoices_proration_dedup") || indexExists(t, db, "idx_invoices_billing_period_slot") {
		t.Error("after the Up, idx_invoices_proration_dedup or idx_invoices_billing_period_slot still exists")
	}
	// The slot's whole rule: its columns, and each clause of its predicate.
	const slot = `CREATE UNIQUE INDEX idx_invoices_billing_period_dedup ON public.invoices USING btree (tenant_id, subscription_id, billing_period_start, billing_period_end) WHERE ((status <> 'voided'::text) AND (billing_reason IS DISTINCT FROM 'subscription_update'::text) AND (billing_reason IS DISTINCT FROM 'manual'::text))`
	if got := noDraftScalar[string](t, db, `SELECT pg_get_indexdef('idx_invoices_billing_period_dedup'::regclass)`); got != slot {
		t.Errorf("after the Up, the period slot is\n%s\nwant\n%s", got, slot)
	}
	if err := deadContractExec(ctx, db, ricPeriodInvoice("inv_ric_second", "subscription_cycle")); !isUniqueViolation(err, "idx_invoices_billing_period_dedup") {
		t.Errorf("after the Up, a second period invoice for the period: %v, want idx_invoices_billing_period_dedup to refuse it", err)
	}
	if err := deadContractExec(ctx, db, ricPeriodInvoice("inv_ric_change2", "subscription_update")); err != nil {
		t.Errorf("after the Up, a second plan-change invoice for the period: %v, want it kept out of the slot", err)
	}
	if n := noDraftScalar[int](t, db, `SELECT count(*) FROM pg_class WHERE relname = 'subscription_item_changes'`); n != 0 {
		t.Error("after the Up, the subscription_item_changes table still exists")
	}
	if n := noDraftScalar[int](t, db, `SELECT count(*) FROM pg_proc WHERE proname = 'record_subscription_item_change'`); n != 0 {
		t.Error("after the Up, record_subscription_item_change() still exists")
	}
	if err := deadContractExec(ctx, db, `UPDATE subscription_items SET quantity = 2 WHERE id = 'si_ric'`); err != nil {
		t.Errorf("after the Up, an item write: %v, want no trigger in its way", err)
	}
	// The two refusals the log's trigger carried stay (ADR-101).
	if err := deadContractExec(ctx, db, `UPDATE subscription_items SET deleted_at = NULL WHERE id = 'si_ric_gone'`); err == nil || !strings.Contains(err.Error(), "ADR-101") {
		t.Errorf("after the Up, bringing a removed item back: %v, want it refused", err)
	}
	if err := deadContractExec(ctx, db, `DELETE FROM subscription_items WHERE id = 'si_ric'`); err == nil || !strings.Contains(err.Error(), "ADR-101") {
		t.Errorf("after the Up, deleting an item of a live subscription: %v, want it refused", err)
	}
	// The subscription with no item left is canceled; the other is not.
	const subs = `SELECT string_agg(id || ' ' || status || ' ' || (canceled_at IS NOT NULL), E'\n' ORDER BY id) FROM subscriptions`
	if got, want := noDraftScalar[string](t, db, subs), "sub_ric active false\nsub_ric_empty canceled true"; got != want {
		t.Errorf("after the Up, the subscriptions are:\n%s\nwant:\n%s", got, want)
	}

	// One line per endpoint: its list, whether it is active, whether it is
	// deleted.
	const endpoints = `SELECT string_agg(id || ' ' || events::text || ' ' || active || ' ' || (deleted_at IS NOT NULL), E'\n' ORDER BY id)
		FROM webhook_endpoints`
	const wantEndpoints = `whe_family ["subscription.*"] true false
whe_items ["subscription.item.updated", "subscription.item.removed"] false true
whe_mixed ["subscription.created", "invoice.paid"] true false
whe_pending ["subscription.pending_change.applied"] true false`
	if got := noDraftScalar[string](t, db, endpoints); got != wantEndpoints {
		t.Errorf("after the Up, the webhook endpoints are:\n%s\nwant:\n%s", got, wantEndpoints)
	}

	// The Down rebuilds the old slot, which keeps plan-change invoices out
	// by source_plan_changed_at, and the column comes back empty: the two
	// plan-change invoices now take the period's slot beside the period's
	// invoice, so the build fails until they are voided.
	if _, err := down(ctx, dsn, migrationFiles(), removeItemChangesVersion-1); err == nil {
		t.Fatal("Down with plan-change invoices sharing the period's slot: no error, want the old index's build to fail on them")
	}
	if err := deadContractExec(ctx, db, `UPDATE invoices SET status = 'voided', voided_at = now() WHERE id IN ('inv_ric_change', 'inv_ric_change2')`); err != nil {
		t.Fatalf("void the plan-change invoices: %v", err)
	}
	if _, err := down(ctx, dsn, migrationFiles(), removeItemChangesVersion-1); err != nil {
		t.Fatalf("Down to %d: %v", removeItemChangesVersion-1, err)
	}
	for _, col := range []string{"source_plan_changed_at", "source_subscription_item_id", "source_change_type"} {
		if !columnExists(t, db, "invoices", col) {
			t.Errorf("after the Down, invoices.%s is missing", col)
		}
	}
	if n := noDraftScalar[int](t, db, `SELECT count(*) FROM invoices WHERE source_plan_changed_at IS NOT NULL`); n != 0 {
		t.Errorf("after the Down, %d invoices carry source_plan_changed_at, want 0: the columns come back empty", n)
	}
	for _, name := range []string{"idx_invoices_proration_dedup", "idx_invoices_billing_period_dedup"} {
		if !indexExists(t, db, name) {
			t.Errorf("after the Down, %s is missing", name)
		}
	}
	if indexExists(t, db, "idx_invoices_billing_period_slot") {
		t.Error("after the Down, idx_invoices_billing_period_slot still exists")
	}
	if n := noDraftScalar[int](t, db, `SELECT count(*) FROM subscription_item_changes`); n != 0 {
		t.Errorf("after the Down, the item-change log has %d rows, want 0", n)
	}
	if err := deadContractExec(ctx, db, `UPDATE subscription_items SET quantity = 3 WHERE id = 'si_ric'`); err != nil {
		t.Fatalf("after the Down, an item write: %v", err)
	}
	if n := noDraftScalar[int](t, db, `SELECT count(*) FROM subscription_item_changes WHERE change_type = 'quantity'`); n != 1 {
		t.Errorf("after the Down, a quantity change wrote %d item-change rows, want 1: the trigger is back", n)
	}

	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}
