package migrate

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
)

// shapesVersion is 00277_drop_graduated_and_package_prices.sql.
const shapesVersion = 277

// shapesSeed has these prices, each on meter calls with labels of its own.
// Every subscription is in its December period, not billed yet: sub_a is
// on plan a; sub_n is on plan n since Dec 10, on plan m from Nov 20 and on
// plan k before; sub_c, on plan c, is canceled; no one is on plan b.
//   - prc_grad (plan a): graduated, its only version;
//   - prc_edit (plan a): package, then per_unit from Jan 1;
//   - prc_old (plan a): graduated, then per_unit from Nov 1, before the
//     period;
//   - prc_rm (plan a): graduated, removed from Jan 1;
//   - prc_unit (plan a): per_unit;
//   - prc_cut (plan a): graduated, then per_unit from Dec 1, as the period
//     starts;
//   - prc_free (plan b): graduated, its only version;
//   - prc_gone (plan b): package, removed on Nov 15;
//   - prc_m (plan m): graduated, removed on Dec 20;
//   - prc_k (plan k): graduated, then per_unit from Dec 15;
//   - prc_c (plan c): graduated, then per_unit from Dec 5;
//   - prc_t, in test mode (plan t): package, its only version.
//
// It is raw SQL: this release has no code that writes a graduated or a
// package price.
const shapesSeed = `
INSERT INTO tenants (id, name, status) VALUES ('ten_s', 'Shapes', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES
 ('cus_a', 'ten_s', 'c_a', 'C'), ('cus_n', 'ten_s', 'c_n', 'C'), ('cus_c', 'ten_s', 'c_c', 'C');
INSERT INTO meters (id, tenant_id, event_name, name) VALUES ('mtr_s', 'ten_s', 'calls', 'Calls');
INSERT INTO plans (id, tenant_id, code, name, currency) VALUES
 ('pln_a', 'ten_s', 'a', 'A', 'USD'), ('pln_b', 'ten_s', 'b', 'B', 'USD'),
 ('pln_m', 'ten_s', 'm', 'M', 'USD'), ('pln_n', 'ten_s', 'n', 'N', 'USD'),
 ('pln_k', 'ten_s', 'k', 'K', 'USD'), ('pln_c', 'ten_s', 'c', 'C', 'USD');
INSERT INTO plan_prices (id, tenant_id, plan_id, meter_id, dimension_match) VALUES
 ('prc_grad', 'ten_s', 'pln_a', 'mtr_s', '{"k": "grad"}'), ('prc_edit', 'ten_s', 'pln_a', 'mtr_s', '{"k": "edit"}'),
 ('prc_old', 'ten_s', 'pln_a', 'mtr_s', '{"k": "old"}'), ('prc_rm', 'ten_s', 'pln_a', 'mtr_s', '{"k": "rm"}'),
 ('prc_unit', 'ten_s', 'pln_a', 'mtr_s', '{"k": "unit"}'), ('prc_free', 'ten_s', 'pln_b', 'mtr_s', '{"k": "free"}'),
 ('prc_gone', 'ten_s', 'pln_b', 'mtr_s', '{"k": "gone"}'), ('prc_m', 'ten_s', 'pln_m', 'mtr_s', '{"k": "m"}'),
 ('prc_cut', 'ten_s', 'pln_a', 'mtr_s', '{"k": "cut"}'), ('prc_k', 'ten_s', 'pln_k', 'mtr_s', '{"k": "k"}'),
 ('prc_c', 'ten_s', 'pln_c', 'mtr_s', '{"k": "c"}');
INSERT INTO plan_price_versions (id, tenant_id, price_id, valid_from, removed, mode, unit_amount_cents, tiers, package_size, package_amount_cents) VALUES
 ('ppv_grad', 'ten_s', 'prc_grad', '2026-08-01Z', false, 'graduated', NULL, '[{"up_to": null, "unit_amount_cents": "2"}]', NULL, NULL),
 ('ppv_edit1', 'ten_s', 'prc_edit', '2026-08-01Z', false, 'package', NULL, NULL, 100, 50),
 ('ppv_edit2', 'ten_s', 'prc_edit', '2027-01-01Z', false, 'per_unit', 1, NULL, NULL, NULL),
 ('ppv_old1', 'ten_s', 'prc_old', '2026-08-01Z', false, 'graduated', NULL, '[{"up_to": null, "unit_amount_cents": "2"}]', NULL, NULL),
 ('ppv_old2', 'ten_s', 'prc_old', '2026-11-01Z', false, 'per_unit', 3, NULL, NULL, NULL),
 ('ppv_rm1', 'ten_s', 'prc_rm', '2026-08-01Z', false, 'graduated', NULL, '[{"up_to": null, "unit_amount_cents": "2"}]', NULL, NULL),
 ('ppv_rm2', 'ten_s', 'prc_rm', '2027-01-01Z', true, NULL, NULL, NULL, NULL, NULL),
 ('ppv_unit', 'ten_s', 'prc_unit', '2026-08-01Z', false, 'per_unit', 4, NULL, NULL, NULL),
 ('ppv_free', 'ten_s', 'prc_free', '2026-08-01Z', false, 'graduated', NULL, '[{"up_to": null, "unit_amount_cents": "2"}]', NULL, NULL),
 ('ppv_gone1', 'ten_s', 'prc_gone', '2026-08-01Z', false, 'package', NULL, NULL, 100, 50),
 ('ppv_gone2', 'ten_s', 'prc_gone', '2026-11-15Z', true, NULL, NULL, NULL, NULL, NULL),
 ('ppv_m1', 'ten_s', 'prc_m', '2026-08-01Z', false, 'graduated', NULL, '[{"up_to": null, "unit_amount_cents": "2"}]', NULL, NULL),
 ('ppv_m2', 'ten_s', 'prc_m', '2026-12-20Z', true, NULL, NULL, NULL, NULL, NULL),
 ('ppv_cut1', 'ten_s', 'prc_cut', '2026-08-01Z', false, 'graduated', NULL, '[{"up_to": null, "unit_amount_cents": "2"}]', NULL, NULL),
 ('ppv_cut2', 'ten_s', 'prc_cut', '2026-12-01Z', false, 'per_unit', 8, NULL, NULL, NULL),
 ('ppv_k1', 'ten_s', 'prc_k', '2026-08-01Z', false, 'graduated', NULL, '[{"up_to": null, "unit_amount_cents": "2"}]', NULL, NULL),
 ('ppv_k2', 'ten_s', 'prc_k', '2026-12-15Z', false, 'per_unit', 7, NULL, NULL, NULL),
 ('ppv_c1', 'ten_s', 'prc_c', '2026-08-01Z', false, 'graduated', NULL, '[{"up_to": null, "unit_amount_cents": "2"}]', NULL, NULL),
 ('ppv_c2', 'ten_s', 'prc_c', '2026-12-05Z', false, 'per_unit', 6, NULL, NULL, NULL);
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, plan_id, canceled_at,
                           started_at, current_billing_period_start, current_billing_period_end, next_billing_at) VALUES
 ('sub_a', 'ten_s', 'a', 'S', 'cus_a', 'active', 'pln_a', NULL, '2026-08-01Z', '2026-12-01Z', '2027-01-01Z', '2027-01-01Z'),
 ('sub_n', 'ten_s', 'n', 'S', 'cus_n', 'active', 'pln_n', NULL, '2026-08-01Z', '2026-12-01Z', '2027-01-01Z', '2027-01-01Z'),
 ('sub_c', 'ten_s', 'c', 'S', 'cus_c', 'canceled', 'pln_c', '2026-12-03Z', '2026-08-01Z', '2026-12-01Z', '2027-01-01Z', '2027-01-01Z');
INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, ends_at, source) VALUES
 ('ten_s', 'sub_n', 'pln_k', '2026-08-01Z', '2026-11-20Z', 'test'),
 ('ten_s', 'sub_n', 'pln_m', '2026-11-20Z', '2026-12-10Z', 'test'),
 ('ten_s', 'sub_n', 'pln_n', '2026-12-10Z', NULL, 'test');
SELECT set_config('app.livemode', 'off', true);
INSERT INTO meters (id, tenant_id, event_name, name) VALUES ('mtr_t', 'ten_s', 'calls', 'Calls');
INSERT INTO plans (id, tenant_id, code, name, currency) VALUES ('pln_t', 'ten_s', 't', 'T', 'USD');
INSERT INTO plan_prices (id, tenant_id, plan_id, meter_id) VALUES ('prc_t', 'ten_s', 'pln_t', 'mtr_t');
INSERT INTO plan_price_versions (id, tenant_id, price_id, valid_from, removed, mode, unit_amount_cents, tiers, package_size, package_amount_cents) VALUES
 ('ppv_t', 'ten_s', 'prc_t', '2026-08-01Z', false, 'package', NULL, NULL, 10, 7);`

// The upgrade stops while a graduated or package version can still price
// usage, names each, in both modes, and changes nothing; the upgrade note's
// query lists the same ones. These do not stop it: a version superseded
// before the period or as it starts, one on a plan only a canceled
// subscription is on or whose time is billed, and a removed one on a plan no
// one is on. The note's statement
// for a stopped database, run for each one, lets the upgrade run: the
// columns go, the unread versions with them, and per_unit rates stay. Down
// brings the columns back, and Up runs again.
func TestDropGraduatedAndPackagePrices_StopsWhileOneCanPrice(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_graduated_and_package")
	ctx := context.Background()
	files := filesBefore(t, shapesVersion+1)
	if err := up(ctx, dsn, filesBefore(t, shapesVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, shapesSeed)
	query, statement := noteBlocks(t, "00277")
	var listed []string
	if err := withBypass(ctx, db, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT version_id FROM (` + query + `) q ORDER BY version_id`)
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
	want := []string{"ppv_edit1", "ppv_free", "ppv_grad", "ppv_m1", "ppv_rm1", "ppv_t"}
	if !slices.Equal(listed, want) {
		t.Fatalf("the note's query lists %v, want %v", listed, want)
	}

	err := up(ctx, dsn, files)
	if err == nil {
		t.Fatal("the upgrade ran with graduated and package versions that can still price usage")
	}
	for _, w := range []string{
		"\n  account ten_s, live mode: price prc_edit of plan a (pln_a), on meter calls, is package in version ppv_edit1, until 2027-01-01 00:00 UTC",
		"\n  account ten_s, live mode: price prc_grad of plan a (pln_a), on meter calls, is graduated in version ppv_grad",
		"\n  account ten_s, live mode: price prc_rm of plan a (pln_a), on meter calls, is graduated in version ppv_rm1, until 2027-01-01 00:00 UTC",
		"\n  account ten_s, live mode: price prc_free of plan b (pln_b), on meter calls, is graduated in version ppv_free",
		"\n  account ten_s, live mode: price prc_m of plan m (pln_m), on meter calls, is graduated in version ppv_m1, until 2026-12-20 00:00 UTC",
		"\n  account ten_s, test mode: price prc_t of plan t (pln_t), on meter calls, is package in version ppv_t",
		"docs/upgrades.md#migration-00277-graduated-and-package-prices-are-removed",
	} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("the error does not say %q: %v", w, err)
		}
	}
	if n := strings.Count(err.Error(), "\n  account "); n != len(want) {
		t.Errorf("the error names %d versions, want %d: %v", n, len(want), err)
	}
	if !columnExists(t, db, "plan_price_versions", "tiers") {
		t.Fatal("the stopped upgrade dropped plan_price_versions.tiers")
	}

	for _, id := range want {
		execBypass(t, db, strings.NewReplacer("<version_id>", id, "<rate>", "5").Replace(statement))
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up with every named version per_unit: %v", err)
	}
	for _, c := range []string{"mode", "tiers", "package_size", "package_amount_cents"} {
		if columnExists(t, db, "plan_price_versions", c) {
			t.Errorf("plan_price_versions.%s is still there", c)
		}
	}
	rates := map[string]string{}
	if err := withBypass(ctx, db, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id, COALESCE(unit_amount_cents::text, 'removed') FROM plan_price_versions WHERE tenant_id = 'ten_s'`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, rate string
			if err := rows.Scan(&id, &rate); err != nil {
				return err
			}
			rates[id] = rate
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	// ppv_old1, ppv_gone1, ppv_cut1, ppv_k1 and ppv_c1 priced nothing: they
	// go. The rest keep their rate, and the named ones have the statement's.
	wantRates := map[string]string{
		"ppv_grad": "5", "ppv_edit1": "5", "ppv_edit2": "1", "ppv_old2": "3", "ppv_rm1": "5", "ppv_rm2": "removed",
		"ppv_unit": "4", "ppv_free": "5", "ppv_gone2": "removed", "ppv_m1": "5", "ppv_m2": "removed", "ppv_t": "5",
		"ppv_cut2": "8", "ppv_k2": "7", "ppv_c2": "6",
	}
	if len(rates) != len(wantRates) {
		t.Errorf("versions after the upgrade: %v, want %v", rates, wantRates)
	}
	for id, w := range wantRates {
		if rates[id] != w {
			t.Errorf("version %s: rate %q, want %q", id, rates[id], w)
		}
	}

	if _, err := down(ctx, dsn, files, shapesVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if !columnExists(t, db, "plan_price_versions", "tiers") {
		t.Error("Down did not bring plan_price_versions.tiers back")
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}
