package migrate

import (
	"context"
	"strings"
	"testing"
)

// untaxedPendingDraftsVersion is 00299_untaxed_pending_usage_drafts.sql.
const untaxedPendingDraftsVersion = 299

// untaxedPendingDraftsSeed is a database after 00298 that still holds usage
// drafts with tax pending: ten_s uses Stripe Tax, so only its test mode can
// hold one (00294 stops on live mode), ten_n has charged no tax since, and
// ten_d has no settings row. In USD cents. What the migration writes as
// untaxed: U-TEST (test mode on ten_s, every tax fact set), U-NONE (live on
// ten_n) and U-DFLT (live on ten_d). What stops it: U-CALC (a calculation),
// U-AMT (a tax amount), U-LINE (a line's tax) and U-LIVE (live, tax ok, a
// calculation not recorded at Stripe). What it leaves alone: M-PEND (an
// operator's draft, which keeps its tax), U-OK (test mode, tax ok, a
// calculation not recorded) and U-REC (live, tax ok, its calculation
// recorded).
const untaxedPendingDraftsSeed = `
INSERT INTO tenants (id, name, status) VALUES ('ten_s', 'Stripe Tax', 'active'), ('ten_n', 'No tax', 'active'), ('ten_d', 'No settings', 'active');
INSERT INTO tenant_settings (tenant_id, tax_provider, tax_rate) VALUES ('ten_s', 'stripe_tax', 0), ('ten_n', 'none', 0);
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_nia', 'ten_n', 'nia', 'Nia'), ('cus_dee', 'ten_d', 'dee', 'Dee');
INSERT INTO invoices (id, tenant_id, customer_id, invoice_number, billing_reason, status, payment_status, currency,
                      subtotal_cents, tax_amount_cents, total_amount_cents, amount_due_cents, tax_status, tax_provider,
                      tax_name, tax_calculation_id, tax_transaction_id, tax_error_code, tax_pending_reason, tax_deferred_at,
                      tax_next_retry_at, tax_retry_count, billing_period_start, billing_period_end) VALUES
 ('inv_none', 'ten_n', 'cus_nia', 'U-NONE', 'subscription_cycle', 'draft', 'pending', 'USD', 1000, 0, 1000, 1000, 'pending', 'stripe_tax',
  'VAT', '', NULL, 'provider_outage', 'Stripe is down', '2026-11-01Z', '2026-11-01Z', 3, '2026-10-01Z', '2026-11-01Z'),
 ('inv_live', 'ten_n', 'cus_nia', 'U-LIVE', 'subscription_cycle', 'draft', 'pending', 'USD', 1000, 150, 1150, 1150, 'ok', 'stripe_tax',
  '', 'taxcalc_live', NULL, NULL, '', NULL, NULL, 0, '2026-08-01Z', '2026-09-01Z'),
 ('inv_rec', 'ten_n', 'cus_nia', 'U-REC', 'subscription_cycle', 'draft', 'pending', 'USD', 1000, 150, 1150, 1150, 'ok', 'stripe_tax',
  '', 'taxcalc_rec', 'tax_txn_rec', NULL, '', NULL, NULL, 0, '2026-07-01Z', '2026-08-01Z'),
 ('inv_dflt', 'ten_d', 'cus_dee', 'U-DFLT', 'subscription_cycle', 'draft', 'pending', 'USD', 500, 0, 500, 500, 'pending', 'manual',
  '', '', NULL, 'provider_outage', '', NULL, NULL, 0, '2026-10-01Z', '2026-11-01Z');
INSERT INTO invoice_line_items (invoice_id, tenant_id, line_type, description, amount_cents, tax_amount_cents, total_amount_cents) VALUES
 ('inv_none', 'ten_n', 'usage', 'API calls', 1000, 0, 1000),
 ('inv_dflt', 'ten_d', 'usage', 'API calls', 500, 0, 500);
SELECT set_config('app.livemode', 'off', true);
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_tom', 'ten_s', 'tom', 'Tom');
INSERT INTO invoices (id, tenant_id, customer_id, invoice_number, billing_reason, status, payment_status, currency,
                      subtotal_cents, tax_amount_cents, total_amount_cents, amount_due_cents, tax_status, tax_provider,
                      tax_calculation_id, tax_error_code, billing_period_start, billing_period_end) VALUES
 ('inv_test', 'ten_s', 'cus_tom', 'U-TEST', 'subscription_cycle', 'draft', 'pending', 'USD', 2000, 0, 2000, 2000, 'pending', 'stripe_tax', '', 'customer_data_invalid', '2026-11-01Z', '2026-12-01Z'),
 ('inv_calc', 'ten_s', 'cus_tom', 'U-CALC', 'threshold', 'draft', 'pending', 'USD', 1000, 0, 1000, 1000, 'pending', 'stripe_tax', 'taxcalc_old', 'provider_outage', '2026-11-01Z', '2026-12-01Z'),
 ('inv_amt', 'ten_s', 'cus_tom', 'U-AMT', 'subscription_update', 'draft', 'pending', 'USD', 1000, 200, 1200, 1200, 'pending', 'stripe_tax', '', 'provider_outage', '2026-11-01Z', '2026-12-01Z'),
 ('inv_line', 'ten_s', 'cus_tom', 'U-LINE', 'subscription_cycle', 'draft', 'pending', 'USD', 1000, 0, 1000, 1000, 'pending', 'stripe_tax', '', 'provider_outage', '2026-10-01Z', '2026-11-01Z'),
 ('inv_man', 'ten_s', 'cus_tom', 'M-PEND', 'manual', 'draft', 'pending', 'USD', 1000, 0, 1000, 1000, 'pending', 'stripe_tax', '', 'provider_outage', '2026-11-01Z', '2026-12-01Z'),
 ('inv_ok', 'ten_s', 'cus_tom', 'U-OK', 'subscription_cycle', 'draft', 'pending', 'USD', 1000, 200, 1200, 1200, 'ok', 'stripe_tax', 'taxcalc_ok', NULL, '2026-09-01Z', '2026-10-01Z');
UPDATE invoices SET tax_rate = 20, tax_country = 'GB', tax_id = 'GB123', tax_reverse_charge = true, tax_exempt_reason = 'reverse_charge'
 WHERE id = 'inv_test';
INSERT INTO invoice_line_items (invoice_id, tenant_id, line_type, description, amount_cents, tax_amount_cents, total_amount_cents, tax_rate, tax_jurisdiction) VALUES
 ('inv_test', 'ten_s', 'usage', 'API calls', 2000, 0, 2000, 20, 'GB'),
 ('inv_line', 'ten_s', 'usage', 'API calls', 1000, 100, 1100, 0, '');`

// The upgrade stops while a usage draft holds a tax it would mishandle,
// names each, changes nothing and stays at the version before. Once the
// operator has finalized or voided them on v0.12.0, it writes each usage
// draft with tax pending as untaxed, keeping every amount and clearing every
// tax fact, and leaves the operator's draft and the drafts whose tax is ok as
// they were. Down changes nothing and Up runs again.
func TestUntaxedPendingUsageDrafts(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_untaxed_pending_drafts_mig")
	ctx := context.Background()
	files := filesBefore(t, untaxedPendingDraftsVersion+1)
	if err := up(ctx, dsn, filesBefore(t, untaxedPendingDraftsVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, untaxedPendingDraftsSeed)
	state := func() string {
		return onePlanScalar[string](t, db, `SELECT string_agg(i.invoice_number || ' ' || i.tax_status || ' ' || i.total_amount_cents || ' ' ||
		  i.tax_provider || '/' || i.tax_name || '/' || COALESCE(i.tax_error_code, '-') || '/' || i.tax_pending_reason || '/' ||
		  (i.tax_deferred_at IS NULL) || '/' || (i.tax_next_retry_at IS NULL) || '/' || i.tax_retry_count || ' [' ||
		  COALESCE((SELECT string_agg(li.amount_cents || ':' || li.tax_amount_cents || ':' || li.total_amount_cents || ':' || li.tax_reason, ',')
		              FROM invoice_line_items li WHERE li.invoice_id = i.id), '') || ']', '; ' ORDER BY i.invoice_number)
		  FROM invoices i`)
	}
	before := state()

	err := up(ctx, dsn, files)
	if err == nil {
		t.Fatal("Up ran while usage drafts hold a tax")
	}
	for _, name := range []string{
		"account ten_n (live mode): draft U-LIVE (inv_live), customer nia, 150 cents USD tax, calculation taxcalc_live, calculation not recorded at Stripe",
		"account ten_s (test mode): draft U-CALC (inv_calc), customer tom, 0 cents USD tax, calculation taxcalc_old, tax pending",
		"account ten_s (test mode): draft U-AMT (inv_amt), customer tom, 200 cents USD tax, tax pending",
		"account ten_s (test mode): draft U-LINE (inv_line), customer tom, 0 cents USD tax, tax pending",
		"docs/upgrades.md#migration-00299-usage-drafts-waiting-for-tax",
	} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("Up's error does not name %q:\n%v", name, err)
		}
	}
	for _, never := range []string{"U-TEST", "U-NONE", "U-DFLT", "M-PEND", "U-OK", "U-REC"} {
		if strings.Contains(err.Error(), never) {
			t.Errorf("Up's error names %q, which does not stop the upgrade:\n%v", never, err)
		}
	}
	if v := onePlanScalar[int64](t, db, `SELECT max(version_id) FROM goose_db_version`); v != untaxedPendingDraftsVersion-1 {
		t.Errorf("version after the stop = %d, want %d", v, untaxedPendingDraftsVersion-1)
	}
	if got := state(); got != before {
		t.Errorf("the stop changed rows:\n got %s\nwant %s", got, before)
	}

	execBypass(t, db, `UPDATE invoices SET status = 'voided' WHERE id IN ('inv_calc', 'inv_amt', 'inv_line', 'inv_live');`)
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up once cleared: %v", err)
	}
	want := "M-PEND pending 1000 stripe_tax//provider_outage//true/true/0 []; " +
		"U-AMT pending 1200 stripe_tax//provider_outage//true/true/0 []; " +
		"U-CALC pending 1000 stripe_tax//provider_outage//true/true/0 []; " +
		"U-DFLT ok 500 //-//true/true/0 [500:0:500:paid_from_prepaid_credit]; " +
		"U-LINE pending 1000 stripe_tax//provider_outage//true/true/0 [1000:100:1100:]; " +
		"U-LIVE ok 1150 stripe_tax//-//true/true/0 []; " +
		"U-NONE ok 1000 //-//true/true/3 [1000:0:1000:]; " +
		"U-OK ok 1200 stripe_tax//-//true/true/0 []; " +
		"U-REC ok 1150 stripe_tax//-//true/true/0 []; " +
		"U-TEST ok 2000 //-//true/true/0 [2000:0:2000:paid_from_prepaid_credit]"
	if got := state(); got != want {
		t.Errorf("after Up:\n got %s\nwant %s", got, want)
	}
	if n := onePlanScalar[int64](t, db, `SELECT count(*) FROM invoices i
	  WHERE i.id IN ('inv_test', 'inv_none', 'inv_dflt')
	    AND (i.tax_rate <> 0 OR i.tax_country <> '' OR i.tax_id <> '' OR i.tax_reverse_charge OR i.tax_exempt_reason <> ''
	         OR EXISTS (SELECT 1 FROM invoice_line_items li
	                     WHERE li.invoice_id = i.id AND (li.tax_rate <> 0 OR li.tax_jurisdiction <> '')))`); n != 0 {
		t.Errorf("%d drafts written as untaxed keep a tax fact", n)
	}

	after := state()
	if _, err := down(ctx, dsn, files, untaxedPendingDraftsVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if got := state(); got != after {
		t.Errorf("Down changed rows:\n got %s\nwant %s", got, after)
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}
