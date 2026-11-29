package migrate

import (
	"context"
	"testing"
)

// removeLedgerItemChangeSourceVersion is
// 00255_remove_ledger_item_change_source.sql.
const removeLedgerItemChangeSourceVersion = 255

// removeLedgerItemChangeSourceSeed is a customer with a proration credit an
// earlier release granted for a plan change, naming the change in the four
// source columns, and a usage row that drew part of it. Only raw SQL can write
// the source columns: no code path sets them.
const removeLedgerItemChangeSourceSeed = `
INSERT INTO tenants (id, name) VALUES ('ten_rls', 'Remove ledger source');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_rls', 'ten_rls', 'rls', 'RLS');
INSERT INTO plans (id, tenant_id, code, name, currency, billing_interval, status) VALUES ('pln_rls', 'ten_rls', 'rls', 'RLS', 'USD', 'monthly', 'active');
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status) VALUES ('sub_rls', 'ten_rls', 'rls', 'RLS', 'cus_rls', 'active');
INSERT INTO subscription_items (id, tenant_id, subscription_id, plan_id, quantity) VALUES ('si_rls', 'ten_rls', 'sub_rls', 'pln_rls', 1);
INSERT INTO customer_credit_ledger (id, tenant_id, customer_id, entry_type, currency, amount_cents, balance_after, consumed_cents,
		description, created_at, source_subscription_id, source_subscription_item_id, source_plan_changed_at, source_change_type)
	VALUES ('ccl_rls_proration', 'ten_rls', 'cus_rls', 'grant', 'USD', 1500, 1500, 400,
		'Proration credit for a plan change', '2026-04-15T00:00:00Z', 'sub_rls', 'si_rls', '2026-04-15T00:00:00Z', 'plan');
INSERT INTO customer_credit_ledger (id, tenant_id, customer_id, entry_type, currency, amount_cents, balance_after,
		description, created_at, metadata)
	VALUES ('ccl_rls_usage', 'ten_rls', 'cus_rls', 'usage', 'USD', -400, 1100,
		'Applied to invoice RLS-1', '2026-05-01T00:00:00Z', '{"drained_blocks": [{"block_id": "ccl_rls_proration", "take_cents": 400}]}');
`

// ledgerSourceColumns are the four columns 00255 drops.
var ledgerSourceColumns = []string{"source_subscription_id", "source_subscription_item_id", "source_plan_changed_at", "source_change_type"}

// TestRemoveLedgerItemChangeSource_UpAndDown: after 00255 a proration credit
// an earlier release granted stands as it was, less the four source columns:
// its type, amount, balance after, drawn part, description and date, and the
// customer's balance. The columns, their CHECK and foreign key, and the
// index are gone; the ledger's other unique indexes stay. The Down puts the
// columns, the CHECK, the foreign key and the index back, with every column
// empty. The Up then runs again.
//
// Mutation: an Up that deletes the proration credit's row, or rewrites its
// amount, fails on the kept rows; one that keeps a source column fails on
// the columns.
func TestRemoveLedgerItemChangeSource_UpAndDown(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_remove_ledger_item_change_source")
	ctx := context.Background()
	if err := up(ctx, dsn, filesBefore(t, removeLedgerItemChangeSourceVersion)); err != nil {
		t.Fatalf("Up to before %d: %v", removeLedgerItemChangeSourceVersion, err)
	}
	if err := deadContractExec(ctx, db, removeLedgerItemChangeSourceSeed); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// The columns the Up keeps, of every row it must not change, and the
	// balance the rows add up to.
	const kept = `SELECT string_agg(concat_ws(' ', id, entry_type, currency, amount_cents, balance_after, consumed_cents, description, created_at, metadata::text), E'\n' ORDER BY id)
		|| E'\nbalance ' || sum(amount_cents)
		FROM customer_credit_ledger WHERE customer_id = 'cus_rls'`
	keptBefore := noDraftScalar[string](t, db, kept)

	if err := up(ctx, dsn, filesBefore(t, removeLedgerItemChangeSourceVersion+1)); err != nil {
		t.Fatalf("Up: %v", err)
	}

	if got := noDraftScalar[string](t, db, kept); got != keptBefore {
		t.Errorf("the Up changed a ledger row:\nbefore %s\nafter  %s", keptBefore, got)
	}
	for _, col := range ledgerSourceColumns {
		if columnExists(t, db, "customer_credit_ledger", col) {
			t.Errorf("after the Up, customer_credit_ledger.%s still exists", col)
		}
	}
	if indexExists(t, db, "idx_credit_ledger_proration_dedup") {
		t.Error("after the Up, idx_credit_ledger_proration_dedup still exists")
	}
	const sourceConstraints = `SELECT count(*) FROM pg_constraint
		WHERE conname IN ('credit_ledger_source_change_type_check', 'customer_credit_ledger_source_subscription_item_id_fkey')`
	if n := noDraftScalar[int](t, db, sourceConstraints); n != 0 {
		t.Errorf("after the Up, %d of the source columns' constraints still exist, want 0", n)
	}
	for _, name := range []string{"idx_credit_ledger_credit_note_dedup", "idx_credit_ledger_reversal_dedup", "idx_credit_ledger_commit_fund_dedup"} {
		if !indexExists(t, db, name) {
			t.Errorf("after the Up, %s is missing", name)
		}
	}

	if _, err := down(ctx, dsn, migrationFiles(), removeLedgerItemChangeSourceVersion-1); err != nil {
		t.Fatalf("Down to %d: %v", removeLedgerItemChangeSourceVersion-1, err)
	}
	for _, col := range ledgerSourceColumns {
		if !columnExists(t, db, "customer_credit_ledger", col) {
			t.Errorf("after the Down, customer_credit_ledger.%s is missing", col)
		}
	}
	const named = `SELECT count(*) FROM customer_credit_ledger
		WHERE source_subscription_id IS NOT NULL OR source_subscription_item_id IS NOT NULL
		   OR source_plan_changed_at IS NOT NULL OR source_change_type IS NOT NULL`
	if n := noDraftScalar[int](t, db, named); n != 0 {
		t.Errorf("after the Down, %d ledger rows name an item change, want 0: the columns come back empty", n)
	}
	if !indexExists(t, db, "idx_credit_ledger_proration_dedup") {
		t.Error("after the Down, idx_credit_ledger_proration_dedup is missing")
	}
	if n := noDraftScalar[int](t, db, sourceConstraints); n != 2 {
		t.Errorf("after the Down, %d of the source columns' constraints exist, want 2", n)
	}
	if got := noDraftScalar[string](t, db, kept); got != keptBefore {
		t.Errorf("the Down changed a ledger row:\nbefore %s\nafter  %s", keptBefore, got)
	}

	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}
