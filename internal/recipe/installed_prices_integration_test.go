package recipe

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
	"gopkg.in/yaml.v3"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/request/requesttest"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestService_Instantiate_WritesTheRecipesPrices installs the built-in list,
// with every provider and with one, and checks each installed plan against
// the YAML file: the currency, and every price's meter, match and rate,
// Haiku 5.5's two context tiers included. The YAML is read here with its
// own decoder, not the recipe parser, so a fault in the parser, the markup,
// the provider choice or the install shows as a wrong price. Each install
// is made twice, each time in a new account: with no markup, where each
// amount is stored as the same text the file has, and with a markup of
// 12.5, where each is the file's amount × 1.125. Both times the preview
// lists the prices the install wrote, and the plan's record holds the list,
// its version, the markup, the providers and each price's written rate.
func TestService_Instantiate_WritesTheRecipesPrices(t *testing.T) {
	f := newRecipeFixture(t)
	ctx := postgres.WithLivemode(context.Background(), false)

	installs := []struct {
		currency, code string
		providers      []string
	}{
		{"GBP", "ai_gbp", nil},
		{"EUR", "openai_eur", []string{"openai"}},
	}
	for _, markup := range []string{"", "12.5"} {
		factor := decimal.NewFromInt(1)
		if markup != "" {
			factor = factor.Add(decimal.RequireFromString(markup).Shift(-2))
		}
		for _, in := range installs {
			t.Run(fmt.Sprintf("%v markup %q", in.providers, markup), func(t *testing.T) {
				// An account installs the list once, so each install has its own.
				tenantID := testutil.CreateTestTenant(t, f.db, fmt.Sprintf("installed prices %v %s", in.providers, markup))
				want := yamlPrices(t, "ai_models", in.providers)
				if len(want) == 0 {
					t.Fatal("ai_models.yaml: read no prices")
				}

				overrides := map[string]any{"currency": in.currency, "plan_code": in.code}
				if markup != "" {
					// As the handler reads a JSON number.
					overrides[markupKey] = jsonNumber(markup)
				}
				preview, err := f.svc.Preview(ctx, "ai_models", in.providers, overrides)
				if err != nil {
					t.Fatalf("Preview: %v", err)
				}
				inst, err := f.svc.Instantiate(ctx, tenantID, "ai_models", overrides, InstantiateOptions{Providers: in.providers})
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
				rec := planRecord(t, f.db, tenantID, plan.ID)
				wantProviders := in.providers
				if wantProviders == nil {
					wantProviders = []string{"anthropic", "openai"}
				}
				wantMarkup := "0"
				if markup != "" {
					wantMarkup = markup
				}
				if rec.RecipeKey != "ai_models" || rec.RecipeVersion != inst.RecipeVersion ||
					rec.MarkupPercent.String() != wantMarkup || !slices.Equal(rec.Providers, wantProviders) {
					t.Errorf("record: %s %s markup %s %v, want ai_models %s markup %s %v",
						rec.RecipeKey, rec.RecipeVersion, rec.MarkupPercent, rec.Providers, inst.RecipeVersion, wantMarkup, wantProviders)
				}
				if len(rec.WrittenRates) != len(stored) {
					t.Errorf("record: %d written rates, want one for each of the %d prices", len(rec.WrittenRates), len(stored))
				}
				for _, p := range stored {
					if w, ok := rec.WrittenRates[p.ID]; !ok || !w.Equal(p.UnitAmountCents) {
						t.Errorf("record: price %s written as %v, want its rate %s", p.ID, rec.WrittenRates[p.ID], p.UnitAmountCents)
					}
				}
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
					if markup == "" && text[g.ID] != w.UnitAmountCents {
						t.Errorf("%s: stored as %q, file says %q", key, text[g.ID], w.UnitAmountCents)
					}
				}
				if in.providers == nil && tiers != 75 {
					t.Errorf("checked %d prices that name context_tier, want 75: Haiku 5.5's 10 and OpenAI's 65 for long prompts", tiers)
				}
			})
		}
	}
}

// storedRateText returns each price's rate as the database holds it, by
// price id.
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

// planRecord reads a plan's recipe_plans row.
func planRecord(t *testing.T, db *postgres.DB, tenantID, planID string) domain.RecipePlanRecord {
	t.Helper()
	tx, err := db.BeginTx(postgres.WithLivemode(context.Background(), false), postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	rec := domain.RecipePlanRecord{PlanID: planID}
	var written []byte
	if err := tx.QueryRow(`SELECT recipe_key, recipe_version, markup_percent, providers, written_rates
		FROM recipe_plans WHERE plan_id = $1`, planID).Scan(&rec.RecipeKey, &rec.RecipeVersion, &rec.MarkupPercent, &rec.Providers, &written); err != nil {
		t.Fatalf("record of plan %s: %v", planID, err)
	}
	if err := json.Unmarshal(written, &rec.WrittenRates); err != nil {
		t.Fatalf("written rates %s: %v", written, err)
	}
	return rec
}

// yamlPrice is one price as the recipe file writes it.
type yamlPrice struct {
	Meter           string            `yaml:"meter"`
	DimensionMatch  map[string]string `yaml:"dimension_match"`
	UnitAmountCents string            `yaml:"unit_amount_cents"`
}

// yamlPrices reads the recipe file's one plan and returns the prices of
// the providers named, or of every provider, by meter and match.
func yamlPrices(t *testing.T, key string, providers []string) map[string]yamlPrice {
	t.Helper()
	raw, err := recipeFS.ReadFile("recipes/" + key + ".yaml")
	if err != nil {
		t.Fatalf("read %s: %v", key, err)
	}
	var doc struct {
		Plans []struct {
			Providers []struct {
				Name   string      `yaml:"name"`
				Prices []yamlPrice `yaml:"prices"`
			} `yaml:"providers"`
		} `yaml:"plans"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse %s: %v", key, err)
	}
	if len(doc.Plans) != 1 {
		t.Fatalf("%s: %d plans, this test reads one", key, len(doc.Plans))
	}
	out := map[string]yamlPrice{}
	for _, block := range doc.Plans[0].Providers {
		if providers != nil && !slices.Contains(providers, block.Name) {
			continue
		}
		for _, p := range block.Prices {
			k := priceKey(t, p.Meter, p.DimensionMatch)
			if _, dup := out[k]; dup {
				t.Fatalf("%s: two prices for %s", key, k)
			}
			out[k] = p
		}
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

// shapeDiff says how the stored rate differs from the file's × factor, or
// "".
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
	if !g.UnitAmountCents.Equal(dec(w.UnitAmountCents)) {
		return fmt.Sprintf("unit_amount_cents %s, want %s", g.UnitAmountCents, dec(w.UnitAmountCents))
	}
	return ""
}

// Install records under keys no list has: anthropic_style and openai_style,
// which ai_models replaces (an account that applied both), and
// replicate_style, which nothing replaces. The list of instances shows all
// three with their keys, GET /v1/recipes shows ai_models installed (from
// the first record of a list it replaces), installing ai_models changes
// nothing and returns that record, and replicate_style cannot be read or
// installed.
func TestInstallRecords_UnderKeysNoListHas(t *testing.T) {
	f := newRecipeFixture(t)
	tenantID := testutil.CreateTestTenant(t, f.db, "retired lists")
	ctx := postgres.WithLivemode(context.Background(), false)
	first, err := f.svc.Instantiate(ctx, tenantID, "ai_models", nil, InstantiateOptions{Providers: []string{"anthropic"}})
	if err != nil {
		t.Fatal(err)
	}
	// Earlier releases' installs: no writer makes them any more.
	tx, err := f.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE recipe_instances SET recipe_key = 'anthropic_style', recipe_version = '11.0.0' WHERE tenant_id = $1`,
		`INSERT INTO recipe_instances (tenant_id, recipe_key, recipe_version, created_at) VALUES ($1, 'openai_style', '9.0.0', now() - interval '1 day')`,
		`INSERT INTO recipe_instances (tenant_id, recipe_key, recipe_version, created_at) VALUES ($1, 'replicate_style', '7.0.0', now() - interval '2 days')`,
	} {
		if _, err := tx.ExecContext(ctx, q, tenantID); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	instances, err := f.svc.ListInstances(ctx, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, in := range instances {
		keys = append(keys, in.RecipeKey)
	}
	if !slices.Equal(keys, []string{"anthropic_style", "openai_style", "replicate_style"}) {
		t.Errorf("instances %v, want the three records with their keys, newest first", keys)
	}
	recipes, err := f.svc.ListRecipes(ctx, tenantID)
	if err != nil || len(recipes) != 1 || recipes[0].Instantiated == nil || recipes[0].Instantiated.ID != first.ID {
		t.Fatalf("recipes %+v, %v; want ai_models installed by the anthropic_style record", recipes, err)
	}
	again, err := f.svc.Instantiate(ctx, tenantID, "ai_models", nil, InstantiateOptions{})
	if err != nil || again.ID != first.ID {
		t.Errorf("install of ai_models: %s, %v; want the anthropic_style record %s", again.ID, err, first.ID)
	}
	if n := countRows(t, f.db, tenantID, "plans"); n != 1 {
		t.Errorf("plans: %d, want the first install's one", n)
	}
	if _, err := f.svc.Instantiate(ctx, tenantID, "replicate_style", nil, InstantiateOptions{}); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("install of replicate_style: %v, want not found", err)
	}

	routes := NewHandler(f.svc).Routes()
	for path, want := range map[string]string{
		"/":          `"key":"ai_models"`,
		"/instances": `"recipe_key":"replicate_style"`,
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(requesttest.Context(auth.WithTenantID(ctx, tenantID)))
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("GET %s: %d %.300s, want 200 with %s", path, rec.Code, rec.Body, want)
		}
	}
}
