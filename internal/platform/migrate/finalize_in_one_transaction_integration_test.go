package migrate

import (
	"context"
	"strings"
	"testing"
)

// finalizeOneTxVersion is 00326_finalize_in_one_transaction.sql.
const finalizeOneTxVersion = 326

// The upgrade stops while a usage draft or an issued invoice with pending tax
// is left, names each, and changes nothing. Once they are gone it drops the
// four tax-waiting columns. An operator's draft, a top-up
// and a voided invoice do not stop it. No amount changes. Down brings the columns
// back, and Up runs again.
func TestFinalizeInOneTransactionMigration(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_finalize_one_tx_mig")
	ctx := context.Background()
	files := filesBefore(t, finalizeOneTxVersion+1)
	if err := up(ctx, dsn, filesBefore(t, finalizeOneTxVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, `
INSERT INTO tenants (id, name, status) VALUES ('ten_f', 'Finalize', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_f', 'ten_f', 'fay', 'Fay');
INSERT INTO invoices (id, tenant_id, customer_id, invoice_number, billing_reason, status, payment_status, currency,
                      subtotal_cents, total_amount_cents, amount_due_cents, tax_status, billing_period_start, billing_period_end) VALUES
 ('inv_usage', 'ten_f', 'cus_f', 'F-USAGE', 'subscription_cycle', 'draft', 'pending', 'USD', 700, 700, 700, 'ok', '2026-10-01Z', '2026-11-01Z'),
 ('inv_paid', 'ten_f', 'cus_f', 'F-PAID', 'manual', 'paid', 'succeeded', 'USD', 900, 900, 0, 'pending', '2026-10-01Z', '2026-11-01Z'),
 ('inv_open', 'ten_f', 'cus_f', 'F-OPEN', 'manual', 'finalized', 'pending', 'USD', 910, 910, 910, 'pending', '2026-10-01Z', '2026-11-01Z'),
 ('inv_off', 'ten_f', 'cus_f', 'F-OFF', 'manual', 'uncollectible', 'pending', 'USD', 920, 920, 920, 'pending', '2026-10-01Z', '2026-11-01Z'),
 ('inv_noreason', 'ten_f', 'cus_f', 'F-NOREASON', NULL, 'draft', 'pending', 'USD', 400, 400, 400, 'ok', '2026-10-01Z', '2026-11-01Z'),
 ('inv_topup', 'ten_f', 'cus_f', 'F-TOPUP', 'topup', 'draft', 'pending', 'USD', 600, 600, 600, 'ok', '2026-10-01Z', '2026-11-01Z'),
 ('inv_void', 'ten_f', 'cus_f', 'F-VOID', 'manual', 'voided', 'pending', 'USD', 300, 300, 300, 'pending', '2026-10-01Z', '2026-11-01Z'),
 ('inv_draft', 'ten_f', 'cus_f', 'F-DRAFT', 'manual', 'draft', 'pending', 'USD', 500, 500, 500, 'pending', '2026-10-01Z', '2026-11-01Z');`)

	err := up(ctx, dsn, files)
	if err == nil {
		t.Fatal("Up ran with a usage draft and an issued invoice without its tax")
	}
	for _, want := range []string{
		"draft F-USAGE (inv_usage), customer fay, 700 cents USD",
		"finalize or void each draft",
		"paid invoice F-PAID (inv_paid), customer fay, 900 cents USD",
		"finalized invoice F-OPEN (inv_open), customer fay, 910 cents USD",
		"uncollectible invoice F-OFF (inv_off), customer fay, 920 cents USD",
		"docs/upgrades.md#migration-00326-usage-drafts-and-invoices-without-their-tax",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Up's error lacks %q:\n%v", want, err)
		}
	}
	for _, never := range []string{"F-VOID", "F-DRAFT", "F-NOREASON", "F-TOPUP"} {
		if strings.Contains(err.Error(), never) {
			t.Errorf("Up's error names %s, which does not stop the upgrade", never)
		}
	}
	if v := onePlanScalar[int64](t, db, `SELECT max(version_id) FROM goose_db_version`); v != finalizeOneTxVersion-1 || !columnExists(t, db, "invoices", "tax_status") {
		t.Errorf("after the stop: version %d, tax_status there %v; want %d and true", v, columnExists(t, db, "invoices", "tax_status"), finalizeOneTxVersion-1)
	}

	execBypass(t, db, `UPDATE invoices SET status = 'voided' WHERE id = 'inv_usage'; UPDATE invoices SET tax_status = 'ok' WHERE id IN ('inv_paid', 'inv_open', 'inv_off');`)
	amounts := func() string {
		return onePlanScalar[string](t, db, `SELECT string_agg(invoice_number || ' ' || status || ' ' || total_amount_cents || ' ' || amount_due_cents, '; ' ORDER BY id) FROM invoices`)
	}
	before := amounts()
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up once cleared: %v", err)
	}
	for _, c := range []string{"tax_status", "tax_deferred_at", "tax_pending_reason", "tax_error_code"} {
		if columnExists(t, db, "invoices", c) {
			t.Errorf("%s is still there", c)
		}
	}
	if _, err := down(ctx, dsn, files, finalizeOneTxVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if !columnExists(t, db, "invoices", "tax_status") {
		t.Error("Down did not bring back tax_status")
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	if got := amounts(); got != before {
		t.Errorf("the migration changed amounts:\n got %s\nwant %s", got, before)
	}
}
