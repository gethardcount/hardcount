package migrate

import (
	"context"
	"testing"
)

// removePauseCollectionVersion is 00257_remove_pause_collection.sql.
const removePauseCollectionVersion = 257

// removePauseCollectionSeed is the schema before 00257, written by hand: no
// release can set a pause any more. One account has a customer and these
// subscriptions:
//   - sub_paused: a pause in force with no resumes_at, set by dunning for
//     inv_held;
//   - sub_paused_timed: a pause in force until a date to come;
//   - sub_paused_canceled: canceled, its pause still in force;
//   - sub_resumed: a pause whose resumes_at has passed, which the scheduled
//     resumer had not cleared yet;
//   - sub_running: no pause.
//
// The invoices: one held, queued and owed, on each subscription whose pause
// is in force (inv_held, inv_held_timed, inv_held_canceled); a queued one on
// sub_resumed and on sub_running; a queued one-off invoice; and, on
// sub_paused, a draft and a failed invoice that is not queued. Three more
// accounts each have a retry policy, with final action pause, cancel and none.
// The webhook endpoints list: one paused-collection event among others, one
// event alone, both alone, a family and every event.
const removePauseCollectionSeed = `
INSERT INTO tenants (id, name) VALUES ('ten_rpc', 'Remove pause collection'),
	('ten_rpc_pause', 'Pause policy'), ('ten_rpc_cancel', 'Cancel policy'), ('ten_rpc_none', 'None policy');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_rpc', 'ten_rpc', 'rpc', 'RPC');
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, canceled_at,
		pause_collection_behavior, pause_collection_resumes_at, pause_collection_invoice_id) VALUES
	('sub_paused', 'ten_rpc', 'paused', 'Paused', 'cus_rpc', 'active', NULL, 'keep_as_draft', NULL, 'inv_held'),
	('sub_paused_timed', 'ten_rpc', 'paused-timed', 'Paused timed', 'cus_rpc', 'active', NULL, 'keep_as_draft', '2099-01-01T00:00:00Z', NULL),
	('sub_paused_canceled', 'ten_rpc', 'paused-canceled', 'Paused canceled', 'cus_rpc', 'canceled', '2026-10-01T00:00:00Z', 'keep_as_draft', NULL, NULL),
	('sub_resumed', 'ten_rpc', 'resumed', 'Resumed', 'cus_rpc', 'active', NULL, 'keep_as_draft', '2026-01-01T00:00:00Z', NULL),
	('sub_running', 'ten_rpc', 'running', 'Running', 'cus_rpc', 'active', NULL, NULL, NULL, NULL);
INSERT INTO invoices (id, tenant_id, customer_id, subscription_id, invoice_number, billing_period_start, billing_period_end,
		status, payment_status, auto_charge_pending, subtotal_cents, total_amount_cents, amount_due_cents, amount_paid_cents) VALUES
	('inv_held', 'ten_rpc', 'cus_rpc', 'sub_paused', 'RPC-1', '2026-10-01T00:00:00Z', '2026-11-01T00:00:00Z',
		'finalized', 'pending', true, 3000, 3000, 3000, 0),
	('inv_held_timed', 'ten_rpc', 'cus_rpc', 'sub_paused_timed', 'RPC-2', '2026-10-01T00:00:00Z', '2026-11-01T00:00:00Z',
		'finalized', 'pending', true, 3000, 3000, 3000, 0),
	('inv_held_canceled', 'ten_rpc', 'cus_rpc', 'sub_paused_canceled', 'RPC-3', '2026-09-01T00:00:00Z', '2026-10-01T00:00:00Z',
		'finalized', 'pending', true, 3000, 3000, 3000, 0),
	('inv_resumed', 'ten_rpc', 'cus_rpc', 'sub_resumed', 'RPC-4', '2026-10-01T00:00:00Z', '2026-11-01T00:00:00Z',
		'finalized', 'pending', true, 3000, 3000, 3000, 0),
	('inv_running', 'ten_rpc', 'cus_rpc', 'sub_running', 'RPC-5', '2026-10-01T00:00:00Z', '2026-11-01T00:00:00Z',
		'finalized', 'pending', true, 3000, 3000, 3000, 0),
	('inv_one_off', 'ten_rpc', 'cus_rpc', NULL, 'RPC-6', '2026-10-01T00:00:00Z', '2026-11-01T00:00:00Z',
		'finalized', 'pending', true, 3000, 3000, 3000, 0),
	('inv_paused_draft', 'ten_rpc', 'cus_rpc', 'sub_paused', 'RPC-7', '2026-11-01T00:00:00Z', '2026-12-01T00:00:00Z',
		'draft', 'pending', false, 3000, 3000, 3000, 0),
	('inv_paused_failed', 'ten_rpc', 'cus_rpc', 'sub_paused', 'RPC-8', '2026-09-01T00:00:00Z', '2026-10-01T00:00:00Z',
		'finalized', 'failed', false, 3000, 3000, 3000, 0);
INSERT INTO dunning_policies (id, tenant_id, retry_days, final_subscription_action, final_invoice_action) VALUES
	('dpol_pause', 'ten_rpc_pause', '[3, 4, 7]'::jsonb, 'pause', 'mark_uncollectible'),
	('dpol_cancel', 'ten_rpc_cancel', '[3, 4, 7]'::jsonb, 'cancel', 'none'),
	('dpol_none', 'ten_rpc_none', '[3, 4, 7]'::jsonb, 'none', 'none');
INSERT INTO webhook_endpoints (id, tenant_id, url, secret_encrypted, secret_last4, events) VALUES
	('whe_mixed', 'ten_rpc', 'https://example.test/mixed', 'x', 'xxxx', '["subscription.created", "subscription.collection_paused", "invoice.paid"]'),
	('whe_one', 'ten_rpc', 'https://example.test/one', 'x', 'xxxx', '["subscription.collection_resumed"]'),
	('whe_both', 'ten_rpc', 'https://example.test/both', 'x', 'xxxx', '["subscription.collection_paused", "subscription.collection_resumed"]'),
	('whe_family', 'ten_rpc', 'https://example.test/family', 'x', 'xxxx', '["subscription.*"]'),
	('whe_all', 'ten_rpc', 'https://example.test/all', 'x', 'xxxx', '["*"]');
`

// TestRemovePauseCollection_UpAndDown: 00257 takes every invoice a pause in
// force holds out of the automatic charge's queue, and changes nothing else
// about it or about any other invoice. A policy whose final action is pause
// does nothing from then on, and the column's DEFAULT and CHECK lose pause.
// A webhook endpoint that listed only the two paused-collection events is
// deleted with its list kept, and every other list loses the names. The
// pause columns, their CHECKs and index are gone. The Down puts the columns
// back, empty, with their CHECKs and index, and the policy column's DEFAULT
// and CHECK, and leaves the rows as the Up left them; Up runs again.
func TestRemovePauseCollection_UpAndDown(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_remove_pause_collection")
	ctx := context.Background()
	if err := up(ctx, dsn, filesBefore(t, removePauseCollectionVersion)); err != nil {
		t.Fatalf("Up to before %d: %v", removePauseCollectionVersion, err)
	}
	if err := deadContractExec(ctx, db, removePauseCollectionSeed); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// One line per invoice, with every column the Up could touch.
	const invoices = `SELECT string_agg(concat_ws(' ', id, status, payment_status, auto_charge_pending, amount_due_cents, updated_at), E'\n' ORDER BY id)
		FROM invoices`
	const held = `('inv_held', 'inv_held_timed', 'inv_held_canceled')`
	const othersQ = `SELECT string_agg(concat_ws(' ', id, status, payment_status, auto_charge_pending, amount_due_cents, updated_at), E'\n' ORDER BY id)
		FROM invoices WHERE id NOT IN ` + held
	const heldRestQ = `SELECT string_agg(concat_ws(' ', id, status, payment_status, amount_due_cents, updated_at), E'\n' ORDER BY id)
		FROM invoices WHERE id IN ` + held
	othersBefore := noDraftScalar[string](t, db, othersQ)
	heldRestBefore := noDraftScalar[string](t, db, heldRestQ)
	const written = `SELECT (SELECT count(*) FROM audit_log) + (SELECT count(*) FROM webhook_outbox)`
	writtenBefore := noDraftScalar[int](t, db, written)

	if err := up(ctx, dsn, filesBefore(t, removePauseCollectionVersion+1)); err != nil {
		t.Fatalf("Up: %v", err)
	}

	if n := noDraftScalar[int](t, db, `SELECT count(*) FROM invoices WHERE id IN `+held+` AND NOT auto_charge_pending`); n != 3 {
		t.Errorf("after Up, %d of the 3 invoices a pause in force held are out of the queue, want 3", n)
	}
	if got := noDraftScalar[string](t, db, heldRestQ); got != heldRestBefore {
		t.Errorf("Up changed more than the queue flag of a held invoice:\nbefore %s\nafter  %s", heldRestBefore, got)
	}
	if got := noDraftScalar[string](t, db, othersQ); got != othersBefore {
		t.Errorf("Up changed an invoice no pause in force held:\nbefore %s\nafter  %s", othersBefore, got)
	}
	if got := noDraftScalar[int](t, db, written); got != writtenBefore {
		t.Errorf("Up wrote %d audit or outbox rows, want none", got-writtenBefore)
	}

	const policies = `SELECT string_agg(id || ' ' || final_subscription_action || ' ' || final_invoice_action, E'\n' ORDER BY id)
		FROM dunning_policies`
	const wantPolicies = `dpol_cancel cancel none
dpol_none none none
dpol_pause none mark_uncollectible`
	if got := noDraftScalar[string](t, db, policies); got != wantPolicies {
		t.Errorf("after Up, the policies are:\n%s\nwant:\n%s", got, wantPolicies)
	}
	const toPause = `UPDATE dunning_policies SET final_subscription_action = 'pause' WHERE id = 'dpol_none'`
	if got := refusedBy(t, db, toPause); got != "dunning_policies_final_subscription_action_check" {
		t.Errorf("after Up, final action pause: refused by %q, want dunning_policies_final_subscription_action_check", got)
	}
	if !noDraftScalar[bool](t, db, `SELECT convalidated FROM pg_constraint WHERE conname = 'dunning_policies_final_subscription_action_check'`) {
		t.Error("after Up, dunning_policies_final_subscription_action_check is not validated")
	}
	const defaultAction = `SELECT column_default FROM information_schema.columns
		WHERE table_name = 'dunning_policies' AND column_name = 'final_subscription_action'`
	if got := noDraftScalar[string](t, db, defaultAction); got != "'none'::text" {
		t.Errorf("after Up, the final action's DEFAULT is %s, want 'none'::text", got)
	}

	const endpoints = `SELECT string_agg(id || ' ' || events::text || ' ' || active || ' ' || (deleted_at IS NOT NULL), E'\n' ORDER BY id)
		FROM webhook_endpoints`
	const wantEndpoints = `whe_all ["*"] true false
whe_both ["subscription.collection_paused", "subscription.collection_resumed"] false true
whe_family ["subscription.*"] true false
whe_mixed ["subscription.created", "invoice.paid"] true false
whe_one ["subscription.collection_resumed"] false true`
	if got := noDraftScalar[string](t, db, endpoints); got != wantEndpoints {
		t.Errorf("after Up, the webhook endpoints are:\n%s\nwant:\n%s", got, wantEndpoints)
	}

	pauseColumns := []string{"pause_collection_behavior", "pause_collection_resumes_at", "pause_collection_invoice_id"}
	for _, col := range pauseColumns {
		if columnExists(t, db, "subscriptions", col) {
			t.Errorf("after Up, subscriptions.%s still exists", col)
		}
	}
	const pauseObjects = `SELECT (SELECT count(*) FROM pg_constraint WHERE conname IN
			('subscriptions_pause_collection_behavior_check', 'subscriptions_pause_collection_invoice_id_check'))
		+ (SELECT count(*) FROM pg_class WHERE relname = 'idx_subscriptions_pause_collection_resumes_at')`
	if n := noDraftScalar[int](t, db, pauseObjects); n != 0 {
		t.Errorf("after Up, %d of the pause CHECKs and index are left, want 0", n)
	}
	invoicesAfterUp := noDraftScalar[string](t, db, invoices)

	if _, err := down(ctx, dsn, migrationFiles(), removePauseCollectionVersion-1); err != nil {
		t.Fatalf("Down to %d: %v", removePauseCollectionVersion-1, err)
	}
	for _, col := range pauseColumns {
		if !columnExists(t, db, "subscriptions", col) {
			t.Errorf("after the Down, subscriptions.%s is missing", col)
		}
	}
	if n := noDraftScalar[int](t, db, `SELECT count(*) FROM subscriptions WHERE pause_collection_behavior IS NOT NULL
		OR pause_collection_resumes_at IS NOT NULL OR pause_collection_invoice_id IS NOT NULL`); n != 0 {
		t.Errorf("after the Down, %d subscriptions carry a pause, want 0: the columns come back empty", n)
	}
	if n := noDraftScalar[int](t, db, pauseObjects); n != 3 {
		t.Errorf("after the Down, %d of the 2 pause CHECKs and the index are back, want 3", n)
	}
	if got := refusedBy(t, db, `UPDATE subscriptions SET pause_collection_behavior = 'void' WHERE id = 'sub_running'`); got != "subscriptions_pause_collection_behavior_check" {
		t.Errorf("after the Down, pause behavior void: refused by %q, want subscriptions_pause_collection_behavior_check", got)
	}
	if got := refusedBy(t, db, toPause); got != "" {
		t.Errorf("after the Down, final action pause: refused by %q, want accepted", got)
	}
	if got := noDraftScalar[string](t, db, defaultAction); got != "'pause'::text" {
		t.Errorf("after the Down, the final action's DEFAULT is %s, want 'pause'::text", got)
	}
	if got := noDraftScalar[string](t, db, policies); got != wantPolicies {
		t.Errorf("after the Down, the policies are not as the Up left them:\n%s", got)
	}
	if got := noDraftScalar[string](t, db, invoices); got != invoicesAfterUp {
		t.Errorf("after the Down, the invoices are not as the Up left them:\n%s\nwant:\n%s", got, invoicesAfterUp)
	}
	if got := noDraftScalar[string](t, db, endpoints); got != wantEndpoints {
		t.Errorf("after the Down, the webhook endpoints are not as the Up left them:\n%s", got)
	}

	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}
