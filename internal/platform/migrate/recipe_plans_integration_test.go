package migrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"
	"testing"
)

// recipePlansVersion is 00288_recipe_plans.sql.
const recipePlansVersion = 288

// recipePlansSeed holds installs of the two lists ai_models replaces, and
// audit rows for their prices: the shapes releases wrote, and two no
// release wrote (a JSON number, "NaN") to show what they give.
// Account ten_r, live mode:
//   - inst_a, anthropic_style with no markup, made plan pln_a and these
//     prices. Each one's first edit or removal row holds before as:
//   - prc_v12: v0.12.0's shape, mode per_unit and a quoted rate; a later
//     edit's before holds another rate;
//   - prc_main: this release's shape, a quoted rate and no mode;
//   - prc_num: a JSON number with trailing zeros;
//   - prc_grad: graduated; prc_pkg: package; prc_nan: "NaN";
//   - prc_rm: removed, so its row is a delete;
//   - prc_skew: two edits whose clock times are in the wrong order, so the
//     earliest row's before is the other row's after;
//   - prc_never: never edited; a create row, which is not an edit.
//     prc_hand is on pln_a but a person added it, so the install did not list
//     it;
//   - inst_o, openai_style with markup 12.5, made pln_o with prc_o;
//   - a replicate_style install, a list no release ships.
//
// Account ten_r, test mode: inst_t, anthropic_style with markup 30, made
// pln_t with prc_t. Account ten_b: an install with markup 1001, over the
// table's limit, in live mode, and one with markup "abc" in test mode.
const recipePlansSeed = `
INSERT INTO tenants (id, name, status) VALUES ('ten_r', 'Records', 'active'), ('ten_b', 'Bad markups', 'active');
INSERT INTO meters (id, tenant_id, event_name, name) VALUES ('mtr_r', 'ten_r', 'tokens', 'Tokens'), ('mtr_b', 'ten_b', 'tokens', 'Tokens');
INSERT INTO plans (id, tenant_id, code, name, currency) VALUES
 ('pln_a', 'ten_r', 'a', 'A', 'USD'), ('pln_o', 'ten_r', 'o', 'O', 'EUR'), ('pln_b', 'ten_b', 'b', 'B', 'USD');
INSERT INTO plan_prices (id, tenant_id, plan_id, meter_id, dimension_match) VALUES
 ('prc_v12', 'ten_r', 'pln_a', 'mtr_r', '{"k": "v12"}'), ('prc_main', 'ten_r', 'pln_a', 'mtr_r', '{"k": "main"}'),
 ('prc_num', 'ten_r', 'pln_a', 'mtr_r', '{"k": "num"}'), ('prc_grad', 'ten_r', 'pln_a', 'mtr_r', '{"k": "grad"}'),
 ('prc_pkg', 'ten_r', 'pln_a', 'mtr_r', '{"k": "pkg"}'), ('prc_nan', 'ten_r', 'pln_a', 'mtr_r', '{"k": "nan"}'),
 ('prc_rm', 'ten_r', 'pln_a', 'mtr_r', '{"k": "rm"}'), ('prc_never', 'ten_r', 'pln_a', 'mtr_r', '{"k": "never"}'),
 ('prc_hand', 'ten_r', 'pln_a', 'mtr_r', '{"k": "hand"}'), ('prc_o', 'ten_r', 'pln_o', 'mtr_r', '{"k": "o"}'),
 ('prc_skew', 'ten_r', 'pln_a', 'mtr_r', '{"k": "skew"}'),
 ('prc_b', 'ten_b', 'pln_b', 'mtr_b', '{}');
INSERT INTO plan_price_versions (id, tenant_id, price_id, valid_from, removed, unit_amount_cents) VALUES
 ('ppv_v12', 'ten_r', 'prc_v12', '2026-08-01Z', false, 0.0009), ('ppv_main', 'ten_r', 'prc_main', '2026-08-01Z', false, 0.002),
 ('ppv_num', 'ten_r', 'prc_num', '2026-08-01Z', false, 0.0004), ('ppv_grad', 'ten_r', 'prc_grad', '2026-08-01Z', false, 0.001),
 ('ppv_pkg', 'ten_r', 'prc_pkg', '2026-08-01Z', false, 0.001), ('ppv_nan', 'ten_r', 'prc_nan', '2026-08-01Z', false, 0.001),
 ('ppv_rm1', 'ten_r', 'prc_rm', '2026-08-01Z', false, 0.004), ('ppv_rm2', 'ten_r', 'prc_rm', '2026-09-01Z', true, NULL),
 ('ppv_never', 'ten_r', 'prc_never', '2026-08-01Z', false, 0.0002), ('ppv_hand', 'ten_r', 'prc_hand', '2026-08-01Z', false, 0.003),
 ('ppv_o', 'ten_r', 'prc_o', '2026-08-01Z', false, 0.000140625), ('ppv_b', 'ten_b', 'prc_b', '2026-08-01Z', false, 0.001),
 ('ppv_skew', 'ten_r', 'prc_skew', '2026-08-01Z', false, 0.0007);
INSERT INTO recipe_instances (id, tenant_id, recipe_key, recipe_version, overrides, created_object_ids, created_at) VALUES
 ('inst_a', 'ten_r', 'anthropic_style', '11.0.0', '{}',
  '{"plan_ids": ["pln_a"], "price_ids": ["prc_v12", "prc_main", "prc_num", "prc_grad", "prc_pkg", "prc_nan", "prc_rm", "prc_skew", "prc_never"]}', '2026-07-01Z'),
 ('inst_o', 'ten_r', 'openai_style', '9.0.0', '{"markup_percent": "12.5"}', '{"plan_ids": ["pln_o"], "price_ids": ["prc_o"]}', '2026-07-02Z'),
 ('inst_r', 'ten_r', 'replicate_style', '7.0.0', '{}', '{"plan_ids": ["pln_a"], "price_ids": []}', '2026-07-03Z'),
 ('inst_b', 'ten_b', 'anthropic_style', '11.0.0', '{"markup_percent": "1001"}', '{"plan_ids": ["pln_b"], "price_ids": ["prc_b"]}', '2026-07-01Z');
INSERT INTO audit_log (tenant_id, actor_type, actor_id, action, resource_type, resource_id, metadata, created_at) VALUES
 ('ten_r', 'system', 's', 'update', 'plan_price', 'prc_v12',
  '{"before": {"mode": "per_unit", "unit_amount_cents": "0.0005", "tiers": [], "package_size": 0, "package_amount_cents": "0"},
    "after": {"mode": "per_unit", "unit_amount_cents": "0.0007", "tiers": [], "package_size": 0, "package_amount_cents": "0"}}', '2026-08-10Z'),
 ('ten_r', 'system', 's', 'update', 'plan_price', 'prc_v12', '{"before": {"unit_amount_cents": "0.0007"}, "after": {"unit_amount_cents": "0.0009"}}', '2026-08-20Z'),
 ('ten_r', 'system', 's', 'update', 'plan_price', 'prc_main', '{"before": {"unit_amount_cents": "0.00125"}, "after": {"unit_amount_cents": "0.002"}}', '2026-08-10Z'),
 ('ten_r', 'system', 's', 'update', 'plan_price', 'prc_num', '{"before": {"unit_amount_cents": 0.00030}, "after": {"unit_amount_cents": "0.0004"}}', '2026-08-10Z'),
 ('ten_r', 'system', 's', 'update', 'plan_price', 'prc_skew', '{"before": {"unit_amount_cents": "0.0005"}, "after": {"unit_amount_cents": "0.0006"}}', '2026-08-12Z'),
 ('ten_r', 'system', 's', 'update', 'plan_price', 'prc_skew', '{"before": {"unit_amount_cents": "0.0006"}, "after": {"unit_amount_cents": "0.0007"}}', '2026-08-11Z'),
 ('ten_r', 'system', 's', 'update', 'plan_price', 'prc_grad',
  '{"before": {"mode": "graduated", "unit_amount_cents": "0", "tiers": [{"up_to": null, "unit_amount_cents": "2"}], "package_size": 0, "package_amount_cents": "0"}}', '2026-08-10Z'),
 ('ten_r', 'system', 's', 'update', 'plan_price', 'prc_pkg',
  '{"before": {"mode": "package", "unit_amount_cents": "0", "tiers": [], "package_size": 100, "package_amount_cents": "50"}}', '2026-08-10Z'),
 ('ten_r', 'system', 's', 'update', 'plan_price', 'prc_nan', '{"before": {"unit_amount_cents": "NaN"}}', '2026-08-10Z'),
 ('ten_r', 'system', 's', 'delete', 'plan_price', 'prc_rm', '{"before": {"unit_amount_cents": "0.004"}}', '2026-09-01Z'),
 ('ten_r', 'system', 's', 'create', 'plan_price', 'prc_never', '{"after": {"unit_amount_cents": "0.0001"}}', '2026-07-01Z');
SELECT set_config('app.livemode', 'off', true);
INSERT INTO meters (id, tenant_id, event_name, name) VALUES ('mtr_t', 'ten_r', 'tokens', 'Tokens'), ('mtr_bt', 'ten_b', 'tokens', 'Tokens');
INSERT INTO plans (id, tenant_id, code, name, currency) VALUES ('pln_t', 'ten_r', 't', 'T', 'GBP'), ('pln_bt', 'ten_b', 'bt', 'BT', 'USD');
INSERT INTO plan_prices (id, tenant_id, plan_id, meter_id, dimension_match) VALUES
 ('prc_t', 'ten_r', 'pln_t', 'mtr_t', '{}'), ('prc_bt', 'ten_b', 'pln_bt', 'mtr_bt', '{}');
INSERT INTO plan_price_versions (id, tenant_id, price_id, valid_from, removed, unit_amount_cents) VALUES
 ('ppv_t', 'ten_r', 'prc_t', '2026-08-01Z', false, 0.00065), ('ppv_bt', 'ten_b', 'prc_bt', '2026-08-01Z', false, 0.001);
INSERT INTO recipe_instances (id, tenant_id, recipe_key, recipe_version, overrides, created_object_ids, created_at) VALUES
 ('inst_t', 'ten_r', 'anthropic_style', '14.1.0', '{"markup_percent": "30"}', '{"plan_ids": ["pln_t"], "price_ids": ["prc_t"]}', '2026-07-04Z'),
 ('inst_bt', 'ten_b', 'anthropic_style', '14.1.0', '{"markup_percent": "abc"}', '{"plan_ids": ["pln_bt"], "price_ids": ["prc_bt"]}', '2026-07-04Z');`

// recipePlanRow is one recipe_plans row as the test reads it.
type recipePlanRow struct {
	live                 bool
	key, version, markup string
	providers            string
	written              map[string]string
}

// The upgrade gives each plan an install of anthropic_style or openai_style
// made its record, in the install's mode: the list and version, the markup
// (0 when none), the list's provider, and each listed price's written rate.
// That rate is the before of the price's first edit or removal row when it
// is a per-unit rate (with mode per_unit, as v0.12.0 wrote it, or with no
// mode, as this release does) and no other edit's after, else nothing; for
// a price never edited or removed it is the rate now. An install of a list no release ships, or
// with a markup the table refuses, gets no record, and neither stops the
// upgrade. Down drops the table, and Up builds the same records again.
func TestRecipePlans_RecordsEachOldInstall(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_recipe_plans")
	ctx := context.Background()
	files := filesBefore(t, recipePlansVersion+1)
	if err := up(ctx, dsn, filesBefore(t, recipePlansVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, recipePlansSeed)
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up: %v", err)
	}

	want := map[string]recipePlanRow{
		"pln_a": {live: true, key: "anthropic_style", version: "11.0.0", markup: "0", providers: "{anthropic}", written: map[string]string{
			"prc_v12": "0.0005", "prc_main": "0.00125", "prc_num": "0.0003", "prc_rm": "0.004", "prc_never": "0.0002",
		}},
		"pln_o": {live: true, key: "openai_style", version: "9.0.0", markup: "12.5", providers: "{openai}", written: map[string]string{
			"prc_o": "0.000140625",
		}},
		"pln_t": {live: false, key: "anthropic_style", version: "14.1.0", markup: "30", providers: "{anthropic}", written: map[string]string{
			"prc_t": "0.00065",
		}},
	}
	check := func(when string) {
		t.Helper()
		got := recipePlanRows(t, db)
		if len(got) != len(want) {
			t.Errorf("%s: records for %v, want pln_a, pln_o and pln_t", when, slices.Sorted(maps.Keys(got)))
		}
		for plan, w := range want {
			g, ok := got[plan]
			if !ok {
				t.Errorf("%s: no record for %s", when, plan)
				continue
			}
			if g.live != w.live || g.key != w.key || g.version != w.version || g.markup != w.markup || g.providers != w.providers {
				t.Errorf("%s: %s is %+v, want %+v", when, plan, g, w)
			}
			if !maps.Equal(g.written, w.written) {
				t.Errorf("%s: %s written rates %v, want %v", when, plan, g.written, w.written)
			}
		}
	}
	check("after Up")

	if _, err := down(ctx, dsn, files, recipePlansVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if tableExists(t, db, "public.recipe_plans") {
		t.Fatal("Down left recipe_plans")
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	check("after Up again")
}

// recipePlanRows reads every recipe_plans row, by plan.
func recipePlanRows(t *testing.T, db *sql.DB) map[string]recipePlanRow {
	t.Helper()
	out := map[string]recipePlanRow{}
	if err := withBypass(context.Background(), db, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT plan_id, livemode, recipe_key, recipe_version, markup_percent::text, providers::text, written_rates
			FROM recipe_plans`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var plan string
			var r recipePlanRow
			var written []byte
			if err := rows.Scan(&plan, &r.live, &r.key, &r.version, &r.markup, &r.providers, &written); err != nil {
				return err
			}
			if err := json.Unmarshal(written, &r.written); err != nil {
				return err
			}
			out[plan] = r
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	return out
}
