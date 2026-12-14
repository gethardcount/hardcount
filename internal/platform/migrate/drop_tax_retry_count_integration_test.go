package migrate

import (
	"context"
	"testing"
)

// taxRetryCountVersion is 00313_drop_tax_retry_count.sql.
const taxRetryCountVersion = 313

// The upgrade clears a draft's next tax retry time, since nothing retries a
// draft any more, and keeps a finalized invoice's, which schedules its tax
// commit. It drops tax_retry_count and the retry's index. Down brings both
// back, and Up runs again.
func TestDropTaxRetryCount(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_drop_tax_retry_count_mig")
	ctx := context.Background()
	files := filesBefore(t, taxRetryCountVersion+1)
	if err := up(ctx, dsn, filesBefore(t, taxRetryCountVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, `
INSERT INTO tenants (id, name, status) VALUES ('ten_r', 'Retry', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_r', 'ten_r', 'r', 'R');
INSERT INTO invoices (id, tenant_id, customer_id, invoice_number, billing_reason, status, payment_status, currency,
                      subtotal_cents, total_amount_cents, amount_due_cents, tax_status, tax_error_code,
                      tax_next_retry_at, tax_retry_count, billing_period_start, billing_period_end) VALUES
 ('inv_draft', 'ten_r', 'cus_r', 'R-DRAFT', 'manual', 'draft', 'pending', 'USD', 1000, 1000, 1000, 'pending', 'provider_outage',
  '2026-12-16Z', 3, '2026-11-01Z', '2026-12-01Z'),
 ('inv_final', 'ten_r', 'cus_r', 'R-FINAL', 'manual', 'finalized', 'pending', 'USD', 1000, 1000, 1000, 'ok', NULL,
  '2026-12-16Z', 1, '2026-11-01Z', '2026-12-01Z');`)
	scheduled := func() string {
		return onePlanScalar[string](t, db, `SELECT string_agg(invoice_number || ' ' || (tax_next_retry_at IS NOT NULL), '; ' ORDER BY invoice_number) FROM invoices`)
	}
	index := func() bool {
		return onePlanScalar[bool](t, db, `SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = 'idx_invoices_tax_retry_due')`)
	}

	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up: %v", err)
	}
	if got, want := scheduled(), "R-DRAFT false; R-FINAL true"; got != want {
		t.Errorf("after Up, a retry time is set: %s; want %s", got, want)
	}
	if columnExists(t, db, "invoices", "tax_retry_count") || index() {
		t.Error("tax_retry_count or idx_invoices_tax_retry_due is still there")
	}
	if _, err := down(ctx, dsn, files, taxRetryCountVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if !columnExists(t, db, "invoices", "tax_retry_count") || !index() {
		t.Error("Down did not bring back tax_retry_count and idx_invoices_tax_retry_due")
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}
