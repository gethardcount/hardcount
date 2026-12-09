package migrate

import (
	"context"
	"strings"
	"testing"
)

// topupTaxSwitchVersion is 00294_topup_tax_switch.sql.
const topupTaxSwitchVersion = 294

// topupTaxSwitchSeed is a database at the release before 00294. ten_x
// charges 20% tax, ten_s uses Stripe Tax and ten_n charges none. In USD
// cents, what stops the upgrade: credit with no tax that can still pay usage
// (ann's 5000 unspent of a top-up sold without tax, cnc's 3000 a credit note
// gave back, vdr's 1500 a void gave back, owa's and owb's 4000 expired but
// still owed to a close, stu's 10000 on ten_s), ann's unpaid top-up with no
// tax, U-DUE (a usage invoice with tax and 1200 due), U-OFF (one written off
// with 500 of credit applied), and the usage drafts U-DRAFT (tax pending) and
// U-TAXD (tax 200). The rest does not: eve's credit (exempt), rev's credit
// and unpaid top-up (reverse charge), sam's spent credit, exp's expired
// credit no close owes, pro's promotional grant and positive adjustment,
// tia's credit whose purchase carried tax, ann's taxed unpaid top-up, nia's
// credit on ten_n, tom's test-mode credit and invoice, ann's hand-made M-DUE,
// paid U-PAID, untaxed U-NOTAX, U-OFF0 written off with no credit applied,
// and owb's untaxed draft U-OWB.
const topupTaxSwitchSeed = `
INSERT INTO tenants (id, name, status) VALUES ('ten_x', 'Taxed', 'active'), ('ten_s', 'Stripe Tax', 'active'), ('ten_n', 'No tax', 'active');
INSERT INTO tenant_settings (tenant_id, tax_provider, tax_rate) VALUES ('ten_x', 'manual', 20), ('ten_s', 'stripe_tax', 0), ('ten_n', 'manual', 0);
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES
 ('cus_ann', 'ten_x', 'ann', 'Ann'), ('cus_cnc', 'ten_x', 'cnc', 'Cnc'), ('cus_vdr', 'ten_x', 'vdr', 'Vdr'),
 ('cus_owa', 'ten_x', 'owa', 'Owa'), ('cus_owb', 'ten_x', 'owb', 'Owb'), ('cus_eve', 'ten_x', 'eve', 'Eve'),
 ('cus_rev', 'ten_x', 'rev', 'Rev'), ('cus_sam', 'ten_x', 'sam', 'Sam'), ('cus_exp', 'ten_x', 'exp', 'Exp'),
 ('cus_pro', 'ten_x', 'pro', 'Pro'), ('cus_tia', 'ten_x', 'tia', 'Tia'),
 ('cus_stu', 'ten_s', 'stu', 'Stu'), ('cus_nia', 'ten_n', 'nia', 'Nia');
INSERT INTO customer_billing_profiles (customer_id, tenant_id, tax_status) VALUES
 ('cus_eve', 'ten_x', 'exempt'), ('cus_rev', 'ten_x', 'reverse_charge');
INSERT INTO plans (id, tenant_id, code, name, currency) VALUES ('pln_x', 'ten_x', 'x', 'X', 'USD');
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, plan_id,
                           started_at, current_billing_period_start, current_billing_period_end, next_billing_at) VALUES
 ('sub_owa', 'ten_x', 'owa', 'S', 'cus_owa', 'active', 'pln_x', '2025-11-01Z', '2025-11-30Z', '2025-12-31Z', '2025-12-31Z');
INSERT INTO invoices (id, tenant_id, customer_id, invoice_number, billing_reason, status, payment_status, currency,
                      subtotal_cents, tax_amount_cents, total_amount_cents, amount_due_cents, credits_applied_cents,
                      tax_status, billing_period_start, billing_period_end, issued_at) VALUES
 ('inv_t_ann', 'ten_x', 'cus_ann', 'T-ANN', 'topup', 'paid', 'succeeded', 'USD', 10000, 0, 10000, 0, 0, 'ok', '2026-11-01Z', '2026-11-01Z', NULL),
 ('inv_t_tia', 'ten_x', 'cus_tia', 'T-TIA', 'topup', 'paid', 'succeeded', 'USD', 10000, 2000, 12000, 0, 0, 'ok', '2026-11-01Z', '2026-11-01Z', NULL),
 ('inv_tu_ann', 'ten_x', 'cus_ann', NULL, 'topup', 'draft', 'pending', 'USD', 10000, 0, 10000, 10000, 0, 'ok', '2026-12-01Z', '2026-12-01Z', NULL),
 ('inv_tu_tax', 'ten_x', 'cus_ann', NULL, 'topup', 'draft', 'pending', 'USD', 10000, 2000, 12000, 12000, 0, 'ok', '2026-12-01Z', '2026-12-01Z', NULL),
 ('inv_tu_rev', 'ten_x', 'cus_rev', NULL, 'topup', 'draft', 'pending', 'USD', 10000, 0, 10000, 10000, 0, 'ok', '2026-12-01Z', '2026-12-01Z', NULL),
 ('inv_due', 'ten_x', 'cus_ann', 'U-DUE', 'subscription_cycle', 'finalized', 'pending', 'USD', 1000, 200, 1200, 1200, 0, 'ok', '2026-11-01Z', '2026-12-01Z', NULL),
 ('inv_off', 'ten_x', 'cus_ann', 'U-OFF', 'subscription_cycle', 'uncollectible', 'failed', 'USD', 1000, 200, 1200, 700, 500, 'ok', '2026-10-01Z', '2026-11-01Z', NULL),
 ('inv_draft', 'ten_x', 'cus_ann', 'U-DRAFT', 'subscription_cycle', 'draft', 'pending', 'USD', 1000, 0, 1000, 1000, 0, 'pending', '2026-12-01Z', '2027-01-01Z', NULL),
 ('inv_taxd', 'ten_x', 'cus_ann', 'U-TAXD', 'subscription_cycle', 'draft', 'pending', 'USD', 1000, 200, 1200, 1200, 0, 'ok', '2026-08-01Z', '2026-09-01Z', NULL),
 ('inv_man', 'ten_x', 'cus_ann', 'M-DUE', 'manual', 'finalized', 'pending', 'USD', 1000, 200, 1200, 1200, 0, 'ok', '2026-11-01Z', '2026-12-01Z', NULL),
 ('inv_paid', 'ten_x', 'cus_ann', 'U-PAID', 'subscription_cycle', 'paid', 'succeeded', 'USD', 1000, 200, 1200, 0, 0, 'ok', '2026-09-01Z', '2026-10-01Z', NULL),
 ('inv_notax', 'ten_x', 'cus_ann', 'U-NOTAX', 'subscription_cycle', 'finalized', 'pending', 'USD', 1000, 0, 1000, 1000, 0, 'ok', '2026-07-01Z', '2026-08-01Z', NULL),
 ('inv_off0', 'ten_x', 'cus_ann', 'U-OFF0', 'subscription_cycle', 'uncollectible', 'failed', 'USD', 1000, 200, 1200, 1200, 0, 'ok', '2026-06-01Z', '2026-07-01Z', NULL),
 ('inv_owb', 'ten_x', 'cus_owb', 'U-OWB', 'subscription_cycle', 'draft', 'pending', 'USD', 1000, 0, 1000, 1000, 0, 'ok', '2025-11-01Z', '2025-12-01Z', '2025-12-01Z');
INSERT INTO invoice_line_items (invoice_id, tenant_id, line_type, description, amount_cents, tax_amount_cents, total_amount_cents, commit_granted_cents) VALUES
 ('inv_t_ann', 'ten_x', 'add_on', 'Prepaid credit', 10000, 0, 10000, 10000),
 ('inv_t_tia', 'ten_x', 'add_on', 'Prepaid credit', 10000, 2000, 12000, 10000);
INSERT INTO customer_credit_ledger (tenant_id, customer_id, entry_type, grant_kind, source_invoice_id, source_credit_note_id,
                                    source_invoice_reversal_id, amount_cents, consumed_cents, balance_after, description,
                                    currency, expires_at, livemode) VALUES
 ('ten_x', 'cus_ann', 'grant', 'commit', 'inv_t_ann', NULL, NULL, 10000, 5000, 10000, 'top-up', 'USD', NULL, true),
 ('ten_x', 'cus_cnc', 'grant', NULL, NULL, 'cn_1', NULL, 3000, 0, 3000, 'credit note', 'USD', NULL, true),
 ('ten_x', 'cus_vdr', 'grant', NULL, NULL, NULL, 'inv_v', 2000, 500, 2000, 'void', 'USD', NULL, true),
 ('ten_x', 'cus_owa', 'grant', 'commit', NULL, NULL, NULL, 4000, 0, 4000, 'top-up', 'USD', '2026-01-01Z', true),
 ('ten_x', 'cus_owb', 'grant', 'commit', NULL, NULL, NULL, 4000, 0, 4000, 'top-up', 'USD', '2026-01-01Z', true),
 ('ten_x', 'cus_eve', 'grant', 'commit', NULL, NULL, NULL, 10000, 0, 10000, 'top-up', 'USD', NULL, true),
 ('ten_x', 'cus_rev', 'grant', 'commit', NULL, NULL, NULL, 10000, 0, 10000, 'top-up', 'USD', NULL, true),
 ('ten_x', 'cus_sam', 'grant', 'commit', NULL, NULL, NULL, 10000, 10000, 10000, 'top-up', 'USD', NULL, true),
 ('ten_x', 'cus_exp', 'grant', 'commit', NULL, NULL, NULL, 10000, 0, 10000, 'top-up', 'USD', '2026-01-01Z', true),
 ('ten_x', 'cus_pro', 'grant', 'promotional', NULL, NULL, NULL, 10000, 0, 10000, 'promotion', 'USD', NULL, true),
 ('ten_x', 'cus_pro', 'adjustment', NULL, NULL, NULL, NULL, 5000, 0, 15000, 'goodwill', 'USD', NULL, true),
 ('ten_x', 'cus_tia', 'grant', 'commit', 'inv_t_tia', NULL, NULL, 10000, 0, 10000, 'top-up', 'USD', NULL, true),
 ('ten_s', 'cus_stu', 'grant', 'commit', NULL, NULL, NULL, 10000, 0, 10000, 'top-up', 'USD', NULL, true),
 ('ten_n', 'cus_nia', 'grant', 'commit', NULL, NULL, NULL, 10000, 0, 10000, 'top-up', 'USD', NULL, true);
SELECT set_config('app.livemode', 'off', true);
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_tom', 'ten_x', 'tom', 'Tom');
INSERT INTO customer_credit_ledger (tenant_id, customer_id, entry_type, grant_kind, amount_cents, consumed_cents,
                                    balance_after, description, currency)
 VALUES ('ten_x', 'cus_tom', 'grant', 'commit', 10000, 0, 10000, 'top-up', 'USD');
INSERT INTO invoices (id, tenant_id, customer_id, invoice_number, billing_reason, status, payment_status, currency,
                      subtotal_cents, tax_amount_cents, total_amount_cents, amount_due_cents, credits_applied_cents,
                      tax_status, billing_period_start, billing_period_end)
 VALUES ('inv_tom', 'ten_x', 'cus_tom', 'U-TOM', 'subscription_cycle', 'finalized', 'pending', 'USD', 1000, 200, 1200, 1200, 0, 'ok', '2026-11-01Z', '2026-12-01Z');`

// The upgrade stops on an account that charges tax while it holds, in live
// mode, credit with no tax that can still pay usage, an unpaid top-up with
// no tax, a usage invoice with tax that credit can still pay, or a usage
// draft with tax; it names each, changes nothing and stays at the version
// before, and the note's query lists the same. Once the operator has
// cleared them on v0.12.0, it runs. Down changes nothing and Up runs again.
func TestTopupTaxSwitch_StopsWhileOldTaxCanStillMove(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_topup_tax_switch_mig")
	ctx := context.Background()
	files := filesBefore(t, topupTaxSwitchVersion+1)
	if err := up(ctx, dsn, filesBefore(t, topupTaxSwitchVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, topupTaxSwitchSeed)

	listed := noteBlock(t, "00294", "**Before you upgrade, run this query,**")
	got := onePlanScalar[string](t, db, `SELECT string_agg(kind || ' ' || customer || ' ' || COALESCE(invoice, '-') || ' ' || COALESCE(cents::text, '-'), '; ' ORDER BY kind, customer, invoice) FROM (`+listed+`) n`)
	want := "credit with no tax ann - 5000; credit with no tax cnc - 3000; credit with no tax owa - 4000; " +
		"credit with no tax owb - 4000; credit with no tax stu - 10000; credit with no tax vdr - 1500; " +
		"unpaid top-up with no tax ann inv_tu_ann 10000; usage draft with tax ann U-DRAFT -; usage draft with tax ann U-TAXD -; " +
		"usage invoice with tax, amount due ann U-DUE 1200; usage invoice with tax, written off ann U-OFF 500"
	if got != want {
		t.Errorf("the note's query lists\n%s\nwant\n%s", got, want)
	}

	err := up(ctx, dsn, files)
	if err == nil {
		t.Fatal("Up ran with untaxed credit and taxed usage invoices on an account that charges tax")
	}
	for _, name := range []string{
		"customer ann (cus_ann), 5000 cents USD unspent",
		"customer cnc (cus_cnc), 3000 cents USD unspent",
		"customer vdr (cus_vdr), 1500 cents USD unspent",
		"customer owa (cus_owa), 4000 cents USD unspent",
		"customer owb (cus_owb), 4000 cents USD unspent",
		"customer stu (cus_stu), 10000 cents USD unspent",
		"top-up inv_tu_ann, customer ann, 10000 cents USD",
		"invoice U-DUE (inv_due), customer ann, 200 cents USD tax, 1200 cents due",
		"invoice U-OFF (inv_off), customer ann, 200 cents USD tax, written off with 500 cents of credit applied",
		"draft U-DRAFT (inv_draft), customer ann, tax pending",
		"draft U-TAXD (inv_taxd), customer ann, tax 200 cents USD",
	} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("Up's error does not name %q:\n%v", name, err)
		}
	}
	for _, never := range []string{"cus_eve", "cus_rev", "inv_tu_rev", "cus_sam", "cus_exp", "cus_pro", "cus_tia", "inv_tu_tax",
		"cus_nia", "cus_tom", "U-TOM", "M-DUE", "U-PAID", "U-NOTAX", "U-OFF0", "U-OWB"} {
		if strings.Contains(err.Error(), never) {
			t.Errorf("Up's error names %q, which does not stop the upgrade:\n%v", never, err)
		}
	}
	if v := onePlanScalar[int64](t, db, `SELECT max(version_id) FROM goose_db_version`); v != topupTaxSwitchVersion-1 {
		t.Errorf("version after the stop = %d, want %d", v, topupTaxSwitchVersion-1)
	}

	// On v0.12.0 the operator withdraws the top-up, finalizes and collects
	// the drafts, collects U-DUE, voids U-OFF, and refunds or deducts the
	// credit; owa's and owb's is drawn by the close that owes it.
	execBypass(t, db, `
UPDATE invoices SET status = 'voided' WHERE id IN ('inv_tu_ann', 'inv_off');
UPDATE invoices SET status = 'paid', amount_due_cents = 0, tax_status = 'ok' WHERE id IN ('inv_due', 'inv_draft', 'inv_taxd');
UPDATE customer_credit_ledger SET consumed_cents = amount_cents
 WHERE customer_id IN ('cus_ann', 'cus_cnc', 'cus_vdr', 'cus_owa', 'cus_owb', 'cus_stu');`)
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up once cleared: %v", err)
	}
	if _, err := down(ctx, dsn, files, topupTaxSwitchVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}
