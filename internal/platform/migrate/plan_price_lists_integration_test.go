package migrate

import (
	"context"
	"database/sql"
	"testing"
)

// planPriceListsVersion is 00324_plan_price_lists.sql.
const planPriceListsVersion = 324

// Each plan's record of its price list keeps everything but its table's
// name: the version, markup, providers and written rates, in its mode. A
// record made under anthropic_style or openai_style names ai_models. Down
// brings both tables back, the install records without their rows.
func TestPlanPriceLists_KeepsEachRecord(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_plan_price_lists")
	ctx := context.Background()
	files := filesBefore(t, planPriceListsVersion+1)
	if err := up(ctx, dsn, filesBefore(t, planPriceListsVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, `
INSERT INTO tenants (id, name, status) VALUES ('ten_l', 'Lists', 'active');
INSERT INTO plans (id, tenant_id, code, name, currency) VALUES
 ('pln_a', 'ten_l', 'a', 'A', 'USD'), ('pln_o', 'ten_l', 'o', 'O', 'EUR'), ('pln_n', 'ten_l', 'n', 'N', 'USD');
INSERT INTO recipe_plans (plan_id, tenant_id, recipe_key, recipe_version, markup_percent, providers, written_rates) VALUES
 ('pln_a', 'ten_l', 'anthropic_style', '11.0.0', 30, '{anthropic}', '{"prc_1": "0.00065"}'),
 ('pln_o', 'ten_l', 'openai_style', '9.0.0', 0, '{openai}', '{"prc_2": "0.0005"}'),
 ('pln_n', 'ten_l', 'ai_models', '2.0.0', 12.5, '{anthropic,openai}', '{}');
INSERT INTO recipe_instances (tenant_id, recipe_key, recipe_version) VALUES ('ten_l', 'ai_models', '2.0.0');
SELECT set_config('app.livemode', 'off', true);
INSERT INTO plans (id, tenant_id, code, name, currency) VALUES ('pln_t', 'ten_l', 'a', 'A', 'USD');
INSERT INTO recipe_plans (plan_id, tenant_id, recipe_key, recipe_version, markup_percent, providers, written_rates) VALUES
 ('pln_t', 'ten_l', 'anthropic_style', '10.0.0', 0, '{anthropic}', '{}');`)

	want := `pln_a live ai_models 11.0.0 30 {anthropic} {"prc_1": "0.00065"}
pln_n live ai_models 2.0.0 12.5 {anthropic,openai} {}
pln_o live ai_models 9.0.0 0 {openai} {"prc_2": "0.0005"}
pln_t test ai_models 10.0.0 0 {anthropic} {}`
	check := func(when, table, key, version string) {
		t.Helper()
		var got string
		if err := withBypass(ctx, db, func(tx *sql.Tx) error {
			return tx.QueryRow(`SELECT string_agg(concat_ws(' ', plan_id, CASE WHEN livemode THEN 'live' ELSE 'test' END,
				` + key + `, ` + version + `, markup_percent, providers, written_rates), E'\n' ORDER BY plan_id) FROM ` + table).Scan(&got)
		}); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if got != want {
			t.Errorf("%s:\n%s\nwant\n%s", when, got, want)
		}
	}

	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up: %v", err)
	}
	check("after Up", "plan_price_lists", "list_key", "list_version")
	if tableExists(t, db, "public.recipe_plans") || tableExists(t, db, "public.recipe_instances") {
		t.Error("Up left recipe_plans or recipe_instances")
	}
	if _, err := down(ctx, dsn, files, planPriceListsVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	check("after Down", "recipe_plans", "recipe_key", "recipe_version")
	if !tableExists(t, db, "public.recipe_instances") {
		t.Error("Down did not bring recipe_instances back")
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	check("after Up again", "plan_price_lists", "list_key", "list_version")
}
