package pricelist

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/shopspring/decimal"
	"gopkg.in/yaml.v3"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// A plan made from the built-in list has exactly the prices of the YAML
// file, which is read here with its own decoder: a fault in the parser, the
// markup, the provider choice or the write shows as a wrong price. It is
// made with every provider and with one, and with no markup, where each
// amount is stored as the same text the file has, and with a markup of 12.5,
// where each is the file's amount × 1.125. The plan's record holds the list,
// its version, the markup, the providers and each price's written rate.
func TestCreatePlan_WritesTheListsPrices(t *testing.T) {
	f := newIntegrationFixture(t)
	ctx := postgres.WithLivemode(context.Background(), false)

	plans := []struct {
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
		for _, in := range plans {
			t.Run(fmt.Sprintf("%v markup %q", in.providers, markup), func(t *testing.T) {
				tenantID := testutil.CreateTestTenant(t, f.db, fmt.Sprintf("list prices %v %s", in.providers, markup))
				want := yamlPrices(t, "ai_models", in.providers)
				if len(want) == 0 {
					t.Fatal("ai_models.yaml: read no prices")
				}

				input := CreatePlanInput{Name: "AI", Code: in.code, Currency: in.currency, Providers: in.providers}
				if markup != "" {
					m := decimal.RequireFromString(markup)
					input.MarkupPercent = &m
				}
				plan, err := f.svc.CreatePlan(ctx, tenantID, "ai_models", input)
				if err != nil {
					t.Fatalf("CreatePlan: %v", err)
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
				if rec.ListKey != "ai_models" || rec.ListVersion != plan.PriceList.Version ||
					rec.MarkupPercent.String() != wantMarkup || !slices.Equal(rec.Providers, wantProviders) {
					t.Errorf("record: %s %s markup %s %v, want ai_models %s markup %s %v",
						rec.ListKey, rec.ListVersion, rec.MarkupPercent, rec.Providers, plan.PriceList.Version, wantMarkup, wantProviders)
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
						t.Errorf("%s: not on the plan", key)
						continue
					}
					if w.DimensionMatch["context_tier"] != "" {
						tiers++
					}
					if diff := shapeDiff(t, w, factor, g.PriceShape); diff != "" {
						t.Errorf("%s: %s", key, diff)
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

// planRecord reads a plan's plan_price_lists row.
func planRecord(t *testing.T, db *postgres.DB, tenantID, planID string) domain.PlanPriceListRecord {
	t.Helper()
	tx, err := db.BeginTx(postgres.WithLivemode(context.Background(), false), postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	rec := domain.PlanPriceListRecord{PlanID: planID}
	var written []byte
	if err := tx.QueryRow(`SELECT list_key, list_version, markup_percent, providers, written_rates
		FROM plan_price_lists WHERE plan_id = $1`, planID).Scan(&rec.ListKey, &rec.ListVersion, &rec.MarkupPercent, &rec.Providers, &written); err != nil {
		t.Fatalf("record of plan %s: %v", planID, err)
	}
	if err := json.Unmarshal(written, &rec.WrittenRates); err != nil {
		t.Fatalf("written rates %s: %v", written, err)
	}
	return rec
}

// yamlPrice is one price as the list file writes it.
type yamlPrice struct {
	Meter           string            `yaml:"meter"`
	DimensionMatch  map[string]string `yaml:"dimension_match"`
	UnitAmountCents string            `yaml:"unit_amount_cents"`
}

// yamlPrices reads the list's file and returns the prices of the
// providers named, or of every provider, by meter and match.
func yamlPrices(t *testing.T, key string, providers []string) map[string]yamlPrice {
	t.Helper()
	raw, err := listFS.ReadFile("lists/" + key + ".yaml")
	if err != nil {
		t.Fatalf("read %s: %v", key, err)
	}
	var doc struct {
		Providers []struct {
			Name   string      `yaml:"name"`
			Prices []yamlPrice `yaml:"prices"`
		} `yaml:"providers"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse %s: %v", key, err)
	}
	out := map[string]yamlPrice{}
	for _, block := range doc.Providers {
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
