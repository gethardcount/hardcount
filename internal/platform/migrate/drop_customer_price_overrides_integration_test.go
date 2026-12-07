package migrate

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
)

// overridesVersion is 00276_drop_customer_price_overrides.sql.
const overridesVersion = 276

// overridesSeed has one override per customer. The live-mode ones are on
// price prc_a of plan a. Every active subscription is in its December
// period, not billed yet:
//   - cpo_open: no end; c_open's subscription is on plan a;
//   - cpo_ended: ended on Dec 5, inside the period; c_ended is on plan a;
//   - cpo_future: ends on Jan 1, as a price removal ends one; c_future is
//     on plan a;
//   - cpo_old: ended on Nov 20, before the period; c_old is on plan a;
//   - cpo_empty: ended the instant it started, on Dec 3, as a removal on a
//     plan no one had used ends one; c_empty is on plan a;
//   - cpo_other: no end; c_other is on plan b;
//   - cpo_gone: no end; c_gone's subscription on plan a is canceled;
//   - cpo_moved: no end; c_moved is on plan b since Dec 10, on plan a
//     before;
//   - cpo_left: no end; c_left is on plan b since Nov 20, on plan a before;
//   - cpo_t, in test mode: no end, on its own price; c_t is on its plan.
//
// It is raw SQL: this release has no code that writes an override.
const overridesSeed = `
INSERT INTO tenants (id, name, status) VALUES ('ten_o', 'Overrides', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES
 ('cus_open', 'ten_o', 'c_open', 'C'), ('cus_ended', 'ten_o', 'c_ended', 'C'), ('cus_old', 'ten_o', 'c_old', 'C'),
 ('cus_other', 'ten_o', 'c_other', 'C'), ('cus_gone', 'ten_o', 'c_gone', 'C'), ('cus_moved', 'ten_o', 'c_moved', 'C'),
 ('cus_future', 'ten_o', 'c_future', 'C'), ('cus_empty', 'ten_o', 'c_empty', 'C'), ('cus_left', 'ten_o', 'c_left', 'C');
INSERT INTO meters (id, tenant_id, event_name, name) VALUES ('mtr_o', 'ten_o', 'calls', 'Calls');
INSERT INTO plans (id, tenant_id, code, name, currency) VALUES
 ('pln_a', 'ten_o', 'a', 'A', 'USD'), ('pln_b', 'ten_o', 'b', 'B', 'USD');
INSERT INTO plan_prices (id, tenant_id, plan_id, meter_id) VALUES
 ('prc_a', 'ten_o', 'pln_a', 'mtr_o'), ('prc_b', 'ten_o', 'pln_b', 'mtr_o');
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, plan_id, canceled_at,
                           started_at, current_billing_period_start, current_billing_period_end, next_billing_at) VALUES
 ('sub_open', 'ten_o', 'open', 'S', 'cus_open', 'active', 'pln_a', NULL, '2026-08-01Z', '2026-12-01Z', '2027-01-01Z', '2027-01-01Z'),
 ('sub_ended', 'ten_o', 'ended', 'S', 'cus_ended', 'active', 'pln_a', NULL, '2026-08-01Z', '2026-12-01Z', '2027-01-01Z', '2027-01-01Z'),
 ('sub_old', 'ten_o', 'old', 'S', 'cus_old', 'active', 'pln_a', NULL, '2026-08-01Z', '2026-12-01Z', '2027-01-01Z', '2027-01-01Z'),
 ('sub_other', 'ten_o', 'other', 'S', 'cus_other', 'active', 'pln_b', NULL, '2026-08-01Z', '2026-12-01Z', '2027-01-01Z', '2027-01-01Z'),
 ('sub_gone', 'ten_o', 'gone', 'S', 'cus_gone', 'canceled', 'pln_a', '2026-11-10Z', '2026-08-01Z', '2026-11-01Z', '2026-11-10Z', '2026-11-10Z'),
 ('sub_moved', 'ten_o', 'moved', 'S', 'cus_moved', 'active', 'pln_b', NULL, '2026-08-01Z', '2026-12-01Z', '2027-01-01Z', '2027-01-01Z'),
 ('sub_future', 'ten_o', 'future', 'S', 'cus_future', 'active', 'pln_a', NULL, '2026-08-01Z', '2026-12-01Z', '2027-01-01Z', '2027-01-01Z'),
 ('sub_empty', 'ten_o', 'empty', 'S', 'cus_empty', 'active', 'pln_a', NULL, '2026-08-01Z', '2026-12-01Z', '2027-01-01Z', '2027-01-01Z'),
 ('sub_left', 'ten_o', 'left', 'S', 'cus_left', 'active', 'pln_b', NULL, '2026-08-01Z', '2026-12-01Z', '2027-01-01Z', '2027-01-01Z');
INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, ends_at, source) VALUES
 ('ten_o', 'sub_moved', 'pln_a', '2026-08-01Z', '2026-12-10Z', 'test'),
 ('ten_o', 'sub_moved', 'pln_b', '2026-12-10Z', NULL, 'test'),
 ('ten_o', 'sub_left', 'pln_a', '2026-08-01Z', '2026-11-20Z', 'test'),
 ('ten_o', 'sub_left', 'pln_b', '2026-11-20Z', NULL, 'test');
INSERT INTO customer_price_overrides (id, tenant_id, customer_id, price_id, mode, unit_amount_cents, active, created_at, deactivated_at) VALUES
 ('cpo_open', 'ten_o', 'cus_open', 'prc_a', 'per_unit', 4, true, '2026-09-01Z', NULL),
 ('cpo_ended', 'ten_o', 'cus_ended', 'prc_a', 'per_unit', 4, false, '2026-09-01Z', '2026-12-05Z'),
 ('cpo_old', 'ten_o', 'cus_old', 'prc_a', 'per_unit', 4, false, '2026-09-01Z', '2026-11-20Z'),
 ('cpo_other', 'ten_o', 'cus_other', 'prc_a', 'per_unit', 4, true, '2026-09-01Z', NULL),
 ('cpo_gone', 'ten_o', 'cus_gone', 'prc_a', 'per_unit', 4, true, '2026-09-01Z', NULL),
 ('cpo_moved', 'ten_o', 'cus_moved', 'prc_a', 'per_unit', 4, true, '2026-09-01Z', NULL),
 ('cpo_future', 'ten_o', 'cus_future', 'prc_a', 'per_unit', 4, false, '2026-09-01Z', '2027-01-01Z'),
 ('cpo_empty', 'ten_o', 'cus_empty', 'prc_a', 'per_unit', 4, false, '2026-12-03Z', '2026-12-03Z'),
 ('cpo_left', 'ten_o', 'cus_left', 'prc_a', 'per_unit', 4, true, '2026-09-01Z', NULL);
SELECT set_config('app.livemode', 'off', true);
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_t', 'ten_o', 'c_t', 'C');
INSERT INTO meters (id, tenant_id, event_name, name) VALUES ('mtr_t', 'ten_o', 'calls', 'Calls');
INSERT INTO plans (id, tenant_id, code, name, currency) VALUES ('pln_t', 'ten_o', 't', 'T', 'USD');
INSERT INTO plan_prices (id, tenant_id, plan_id, meter_id) VALUES ('prc_t', 'ten_o', 'pln_t', 'mtr_t');
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, plan_id, canceled_at,
                           started_at, current_billing_period_start, current_billing_period_end, next_billing_at) VALUES
 ('sub_t', 'ten_o', 't', 'S', 'cus_t', 'active', 'pln_t', NULL, '2026-08-01Z', '2026-12-01Z', '2027-01-01Z', '2027-01-01Z');
INSERT INTO customer_price_overrides (id, tenant_id, customer_id, price_id, mode, unit_amount_cents, active, created_at, deactivated_at) VALUES
 ('cpo_t', 'ten_o', 'cus_t', 'prc_t', 'per_unit', 4, true, '2026-09-01Z', NULL);`

// The upgrade stops while an override can still price usage not billed yet,
// names each, in both modes, and changes nothing; the upgrade note's query
// lists the same ones. An override that ended before the period or the
// instant it started, one on a plan the customer is not on or left before
// the period, and one whose subscription is canceled do not stop it. The note's statement for a stopped database lets the upgrade run,
// and the table goes. Down brings it back, and Up runs again.
func TestDropCustomerPriceOverrides_StopsWhileOneCanPrice(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_customer_price_overrides")
	ctx := context.Background()
	files := filesBefore(t, overridesVersion+1)
	if err := up(ctx, dsn, filesBefore(t, overridesVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, overridesSeed)
	query, statement := noteBlocks(t, "00276")
	var listed []string
	if err := withBypass(ctx, db, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT override_id FROM (` + query + `) q ORDER BY override_id`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			listed = append(listed, id)
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"cpo_ended", "cpo_future", "cpo_moved", "cpo_open", "cpo_t"}; !slices.Equal(listed, want) {
		t.Fatalf("the note's query lists %v, want %v", listed, want)
	}

	err := up(ctx, dsn, files)
	if err == nil {
		t.Fatal("the upgrade ran with overrides that can still price usage")
	}
	for _, w := range []string{
		"\n  account ten_o, live mode: override cpo_ended gives customer c_ended (cus_ended) its own rate for price prc_a of plan a (pln_a), which subscription ended (sub_ended) bills, until 2026-12-05 00:00 UTC",
		"\n  account ten_o, live mode: override cpo_future gives customer c_future (cus_future) its own rate for price prc_a of plan a (pln_a), which subscription future (sub_future) bills, until 2027-01-01 00:00 UTC",
		"\n  account ten_o, live mode: override cpo_moved gives customer c_moved (cus_moved) its own rate for price prc_a of plan a (pln_a), which subscription moved (sub_moved) bills",
		"\n  account ten_o, live mode: override cpo_open gives customer c_open (cus_open) its own rate for price prc_a of plan a (pln_a), which subscription open (sub_open) bills",
		"\n  account ten_o, test mode: override cpo_t gives customer c_t (cus_t) its own rate for price prc_t of plan t (pln_t), which subscription t (sub_t) bills",
		"docs/upgrades.md#migration-00276-customer-price-overrides-are-removed",
	} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("the error does not say %q: %v", w, err)
		}
	}
	if n := strings.Count(err.Error(), "\n  account "); n != 5 {
		t.Errorf("the error names %d overrides, want 5: %v", n, err)
	}
	if !tableExists(t, db, "public.customer_price_overrides") {
		t.Fatal("the stopped upgrade dropped the table")
	}

	execBypass(t, db, statement)
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up with no override left: %v", err)
	}
	if tableExists(t, db, "public.customer_price_overrides") {
		t.Error("customer_price_overrides is still there")
	}

	if _, err := down(ctx, dsn, files, overridesVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if !tableExists(t, db, "public.customer_price_overrides") {
		t.Error("Down did not bring the table back")
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}
