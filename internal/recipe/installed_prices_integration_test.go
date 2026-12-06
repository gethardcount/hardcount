package recipe

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/shopspring/decimal"
	"gopkg.in/yaml.v3"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestService_Instantiate_WritesTheRecipesPrices installs every built-in
// recipe and checks each installed plan against its YAML file: the currency,
// and every price's meter, match, mode and amounts, Haiku 5.5's two tiers
// included. The YAML is read here with its own decoder, not the recipe
// parser, so a fault in the parser, the markup or the install shows as a
// wrong price. Each recipe is installed twice, each time in a new account:
// with no markup, where each amount is stored as the same text the file
// has, and with a markup of 12.5, where each is the file's amount × 1.125.
// Both times the preview lists the prices the install wrote.
func TestService_Instantiate_WritesTheRecipesPrices(t *testing.T) {
	f := newRecipeFixture(t)
	ctx := postgres.WithLivemode(context.Background(), false)

	installs := []struct{ key, currency, code string }{
		{"anthropic_style", "GBP", "ai_gbp"},
		{"openai_style", "EUR", "openai_eur"},
	}
	for _, markup := range []string{"", "12.5"} {
		tenantID := testutil.CreateTestTenant(t, f.db, "installed prices "+markup)
		factor := decimal.NewFromInt(1)
		if markup != "" {
			factor = factor.Add(decimal.RequireFromString(markup).Shift(-2))
		}
		for _, in := range installs {
			t.Run(fmt.Sprintf("%s markup %q", in.key, markup), func(t *testing.T) {
				want := yamlPrices(t, in.key)
				if len(want) == 0 {
					t.Fatalf("%s.yaml: read no prices", in.key)
				}

				overrides := map[string]any{"currency": in.currency, "plan_code": in.code}
				if markup != "" {
					// As the handler reads a JSON number.
					overrides[markupKey] = decimal.RequireFromString(markup)
				}
				preview, err := f.svc.Preview(ctx, in.key, overrides)
				if err != nil {
					t.Fatalf("Preview: %v", err)
				}
				inst, err := f.svc.Instantiate(ctx, tenantID, in.key, overrides, InstantiateOptions{})
				if err != nil {
					t.Fatalf("Instantiate: %v", err)
				}
				if markup != "" && inst.Overrides[markupKey] != markup {
					t.Errorf("recorded markup %#v, want the string %q", inst.Overrides[markupKey], markup)
				}
				if len(inst.CreatedObjects.PlanIDs) != 1 {
					t.Fatalf("plan ids: %v, want one", inst.CreatedObjects.PlanIDs)
				}
				plan, err := f.pricingSvc.GetPlan(ctx, tenantID, inst.CreatedObjects.PlanIDs[0])
				if err != nil {
					t.Fatalf("GetPlan: %v", err)
				}
				if plan.Code != in.code || plan.Currency != in.currency {
					t.Errorf("plan: code %q currency %q, want %q %q", plan.Code, plan.Currency, in.code, in.currency)
				}

				meters, _, err := f.pricingSvc.ListMetersPage(ctx, tenantID, 100, 0)
				if err != nil {
					t.Fatalf("ListMetersPage: %v", err)
				}
				eventName := make(map[string]string, len(meters))
				for _, m := range meters {
					eventName[m.ID] = m.EventName
				}

				stored, err := f.pricingSvc.ListPlanPrices(ctx, tenantID, plan.ID)
				if err != nil {
					t.Fatalf("ListPlanPrices: %v", err)
				}
				got := make(map[string]domain.PlanPrice, len(stored))
				for _, p := range stored {
					got[priceKey(t, eventName[p.MeterID], p.DimensionMatch)] = p
				}
				if len(stored) != len(want) || len(got) != len(want) {
					t.Errorf("prices: %d stored (%d distinct), want %d", len(stored), len(got), len(want))
				}
				previewed := make(map[string]domain.PriceShape, len(want))
				for _, p := range preview.Objects.Plans[0].Prices {
					previewed[priceKey(t, p.Meter, p.DimensionMatch)] = p.PriceShape
				}
				if len(previewed) != len(want) {
					t.Errorf("preview: %d prices, want %d", len(previewed), len(want))
				}
				text := storedRateText(t, f.db, tenantID, stored)
				tiers := 0
				for _, key := range slices.Sorted(maps.Keys(want)) {
					w := want[key]
					g, ok := got[key]
					if !ok {
						t.Errorf("%s: not installed", key)
						continue
					}
					if w.DimensionMatch["context_tier"] != "" {
						tiers++
					}
					if diff := shapeDiff(t, w, factor, g.PriceShape); diff != "" {
						t.Errorf("%s: %s", key, diff)
					}
					if diff := shapeDiff(t, w, factor, previewed[key]); diff != "" {
						t.Errorf("%s: preview: %s", key, diff)
					}
					if markup == "" && w.Mode == "per_unit" && text[g.ID] != w.UnitAmountCents {
						t.Errorf("%s: stored as %q, file says %q", key, text[g.ID], w.UnitAmountCents)
					}
				}
				if in.key == "anthropic_style" && tiers != 10 {
					t.Errorf("checked %d Haiku 5.5 prices, want both tiers' 5 each", tiers)
				}
			})
		}
	}
}

// storedRateText returns each per-unit price's rate as the database holds
// it, by price id.
func storedRateText(t *testing.T, db *postgres.DB, tenantID string, prices []domain.PlanPrice) map[string]string {
	t.Helper()
	tx, err := db.BeginTx(postgres.WithLivemode(context.Background(), false), postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	out := make(map[string]string, len(prices))
	for _, p := range prices {
		var s sql.NullString
		if err := tx.QueryRow(`SELECT unit_amount_cents::text FROM plan_price_versions WHERE price_id = $1`, p.ID).Scan(&s); err != nil {
			t.Fatalf("price %s: %v", p.ID, err)
		}
		out[p.ID] = s.String
	}
	return out
}

// yamlPrice is one price as the recipe file writes it.
type yamlPrice struct {
	Meter              string            `yaml:"meter"`
	DimensionMatch     map[string]string `yaml:"dimension_match"`
	Mode               string            `yaml:"mode"`
	UnitAmountCents    string            `yaml:"unit_amount_cents"`
	PackageSize        int64             `yaml:"package_size"`
	PackageAmountCents string            `yaml:"package_amount_cents"`
	Tiers              []struct {
		UpTo            *int64 `yaml:"up_to"`
		UnitAmountCents string `yaml:"unit_amount_cents"`
	} `yaml:"tiers"`
}

// yamlPrices reads the recipe file's one plan and returns its prices by
// meter and match.
func yamlPrices(t *testing.T, key string) map[string]yamlPrice {
	t.Helper()
	raw, err := recipeFS.ReadFile("recipes/" + key + ".yaml")
	if err != nil {
		t.Fatalf("read %s: %v", key, err)
	}
	var doc struct {
		Plans []struct {
			Prices []yamlPrice `yaml:"prices"`
		} `yaml:"plans"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse %s: %v", key, err)
	}
	if len(doc.Plans) != 1 {
		t.Fatalf("%s: %d plans, this test reads one", key, len(doc.Plans))
	}
	out := make(map[string]yamlPrice, len(doc.Plans[0].Prices))
	for _, p := range doc.Plans[0].Prices {
		k := priceKey(t, p.Meter, p.DimensionMatch)
		if _, dup := out[k]; dup {
			t.Fatalf("%s: two prices for %s", key, k)
		}
		out[k] = p
	}
	return out
}

func priceKey(t *testing.T, meter string, match map[string]string) string {
	t.Helper()
	if match == nil {
		match = map[string]string{}
	}
	b, err := json.Marshal(match) // map keys marshal sorted
	if err != nil {
		t.Fatal(err)
	}
	return meter + " " + string(b)
}

// shapeDiff says how the stored shape differs from the file's with each
// amount × factor, or "".
func shapeDiff(t *testing.T, w yamlPrice, factor decimal.Decimal, g domain.PriceShape) string {
	t.Helper()
	dec := func(s string) decimal.Decimal {
		if s == "" {
			return decimal.Zero
		}
		d, err := decimal.NewFromString(s)
		if err != nil {
			t.Fatalf("amount %q: %v", s, err)
		}
		return d.Mul(factor)
	}
	if string(g.Mode) != w.Mode {
		return fmt.Sprintf("mode %q, file says %q", g.Mode, w.Mode)
	}
	if !g.UnitAmountCents.Equal(dec(w.UnitAmountCents)) {
		return fmt.Sprintf("unit_amount_cents %s, want %s", g.UnitAmountCents, dec(w.UnitAmountCents))
	}
	if g.PackageSize != w.PackageSize || !g.PackageAmountCents.Equal(dec(w.PackageAmountCents)) {
		return fmt.Sprintf("package %d for %s, want %d for %s", g.PackageSize, g.PackageAmountCents, w.PackageSize, dec(w.PackageAmountCents))
	}
	if len(g.Tiers) != len(w.Tiers) {
		return fmt.Sprintf("%d tiers, file says %d", len(g.Tiers), len(w.Tiers))
	}
	for i, wt := range w.Tiers {
		gt := g.Tiers[i]
		sameBound := (gt.UpTo == nil) == (wt.UpTo == nil) && (gt.UpTo == nil || *gt.UpTo == *wt.UpTo)
		if !sameBound || !gt.UnitAmountCents.Equal(dec(wt.UnitAmountCents)) {
			return fmt.Sprintf("tier %d differs from the file", i)
		}
	}
	return ""
}

// A recipe a release no longer ships leaves its install record: the list of
// instances shows it with its key, the recipes do not, and nothing can read or
// install it.
func TestInstallRecord_OfARecipeNoLongerShipped(t *testing.T) {
	f := newRecipeFixture(t)
	tenantID := testutil.CreateTestTenant(t, f.db, "retired recipe")
	ctx := postgres.WithLivemode(context.Background(), false)
	if _, err := f.svc.Instantiate(ctx, tenantID, "openai_style", nil, InstantiateOptions{}); err != nil {
		t.Fatal(err)
	}
	// An earlier release's install: no writer makes one any more.
	tx, err := f.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE recipe_instances SET recipe_key = 'retired_style' WHERE tenant_id = $1`, tenantID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	instances, err := f.svc.ListInstances(ctx, tenantID)
	if err != nil || len(instances) != 1 || instances[0].RecipeKey != "retired_style" {
		t.Errorf("instances %+v, %v; want the record with its key", instances, err)
	}
	recipes, err := f.svc.ListRecipes(ctx, tenantID)
	if err != nil || len(recipes) != 2 {
		t.Fatalf("%d recipes, %v; want the two that ship", len(recipes), err)
	}
	for _, r := range recipes {
		if r.Instantiated != nil {
			t.Errorf("%s reads as installed", r.Key)
		}
	}
	if _, err := f.svc.Instantiate(ctx, tenantID, "retired_style", nil, InstantiateOptions{}); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("install: %v, want not found", err)
	}
	// One of the two can still be installed: the retired record holds no place.
	if _, err := f.svc.Instantiate(ctx, tenantID, "openai_style", map[string]any{"plan_code": "again"}, InstantiateOptions{}); err != nil {
		t.Errorf("install openai_style: %v", err)
	}
}
