package migrate

import (
	"context"
	"testing"
)

// linkTaxCalculationsVersion is 00314_link_tax_calculations_to_invoices.sql.
const linkTaxCalculationsVersion = 314

// The upgrade links a calculation row that names no invoice to the one
// invoice of its own account that holds its calculation id; two rows of one
// calculation (an earlier release's retry) both link. It leaves alone a row
// that already names an invoice, a row with no calculation id while an
// untaxed invoice's id is empty too, a row whose id two invoices hold, and a
// row whose id only another account's invoice holds. Down changes nothing,
// and Up runs again.
func TestLinkTaxCalculationsToInvoices(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_link_tax_calculations_mig")
	ctx := context.Background()
	files := filesBefore(t, linkTaxCalculationsVersion+1)
	if err := up(ctx, dsn, filesBefore(t, linkTaxCalculationsVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, `
INSERT INTO tenants (id, name, status) VALUES ('ten_1', 'One', 'active'), ('ten_2', 'Two', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_1', 'ten_1', 'c1', 'C1'), ('cus_2', 'ten_2', 'c2', 'C2');
INSERT INTO invoices (id, tenant_id, customer_id, invoice_number, billing_reason, status, payment_status, currency,
                      subtotal_cents, total_amount_cents, amount_due_cents, tax_provider, tax_calculation_id,
                      billing_period_start, billing_period_end) VALUES
 ('inv_one', 'ten_1', 'cus_1', 'T-ONE', 'manual', 'finalized', 'pending', 'USD', 1000, 1000, 1000, 'stripe_tax', 'calc_one', '2026-11-01Z', '2026-12-01Z'),
 ('inv_twin_a', 'ten_1', 'cus_1', 'T-TWIN-A', 'manual', 'finalized', 'pending', 'USD', 1000, 1000, 1000, 'stripe_tax', 'calc_twin', '2026-11-01Z', '2026-12-01Z'),
 ('inv_twin_b', 'ten_1', 'cus_1', 'T-TWIN-B', 'manual', 'finalized', 'pending', 'USD', 1000, 1000, 1000, 'stripe_tax', 'calc_twin', '2026-11-01Z', '2026-12-01Z'),
 ('inv_untaxed', 'ten_1', 'cus_1', 'T-UNTAXED', 'manual', 'finalized', 'pending', 'USD', 1000, 1000, 1000, 'manual', '', '2026-11-01Z', '2026-12-01Z'),
 ('inv_other', 'ten_2', 'cus_2', 'T-OTHER', 'manual', 'finalized', 'pending', 'USD', 1000, 1000, 1000, 'stripe_tax', 'calc_other', '2026-11-01Z', '2026-12-01Z');
INSERT INTO tax_calculations (id, tenant_id, invoice_id, provider, provider_ref, request, response) VALUES
 ('tc_one', 'ten_1', NULL, 'stripe_tax', 'calc_one', '{}', '{}'),
 ('tc_one_retry', 'ten_1', NULL, 'stripe_tax', 'calc_one', '{}', '{}'),
 ('tc_named', 'ten_1', 'inv_twin_a', 'stripe_tax', 'calc_one', '{}', '{}'),
 ('tc_twin', 'ten_1', NULL, 'stripe_tax', 'calc_twin', '{}', '{}'),
 ('tc_manual', 'ten_1', NULL, 'manual', '', '{}', '{}'),
 ('tc_other', 'ten_1', NULL, 'stripe_tax', 'calc_other', '{}', '{}');`)
	links := func() string {
		return onePlanScalar[string](t, db, `SELECT string_agg(id || ' ' || COALESCE(invoice_id, '-'), '; ' ORDER BY id COLLATE "C") FROM tax_calculations`)
	}
	const want = "tc_manual -; tc_named inv_twin_a; tc_one inv_one; tc_one_retry inv_one; tc_other -; tc_twin -"

	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up: %v", err)
	}
	if got := links(); got != want {
		t.Errorf("after Up, links are %s; want %s", got, want)
	}
	if _, err := down(ctx, dsn, files, linkTaxCalculationsVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if got := links(); got != want {
		t.Errorf("after Down, links are %s; want %s", got, want)
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	if got := links(); got != want {
		t.Errorf("after Up again, links are %s; want %s", got, want)
	}
}
