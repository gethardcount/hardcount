package pricelist

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// A plan made from list 1.0.0, the one v0.13.2 has (testdata), at a 30%
// markup with OpenAI, updated to today's list. Every OpenAI price it had
// keeps its labels, so nothing is left alone as gone from the list or
// tying: the update adds the long-prompt, cache-write and new models'
// prices, and moves the two GPT-5.6 rates OpenAI lowered.
func TestApplyUpdate_OpenAIFromList1_0_0(t *testing.T) {
	f := newIntegrationFixture(t)
	tenantID := testutil.CreateTestTenant(t, f.db, "openai from list 1.0.0")
	ctx := postgres.WithLivemode(context.Background(), false)
	old, err := load(os.DirFS("testdata"), "ai_models-1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	oldSvc := testparts.Fill(NewService(f.db, f.store, old, f.pricingSvc, f.costs))
	thirty := decimal.NewFromInt(30)
	made, err := oldSvc.CreatePlan(ctx, tenantID, "ai_models", CreatePlanInput{Name: "AI API", Code: "ai_api_pro", MarkupPercent: &thirty, Providers: []string{"openai"}})
	if err != nil {
		t.Fatalf("make a plan from list 1.0.0: %v", err)
	}
	planID := made.ID

	current, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	svc := testparts.Fill(NewService(f.db, f.store, current, f.pricingSvc, f.costs))
	p, err := svc.PreviewUpdate(ctx, tenantID, planID, UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if p.From.Version != "1.0.0" || p.To.Version != "2.1.0" {
		t.Errorf("preview from %v to %v, want 1.0.0 to 2.1.0", p.From, p.To)
	}
	adds, long, rates := 0, 0, []string{}
	for _, l := range p.Prices.Changes {
		switch l.Kind {
		case kindAdd:
			adds++
			if l.DimensionMatch[contextTierLabel] == "prompt_over_272k" {
				long++
			}
		case kindRate:
			rates = append(rates, l.DimensionMatch["model"]+" "+l.DimensionMatch["token_type"]+" "+l.ListUnitAmountCents.String())
		default:
			t.Errorf("change %s %v, want only adds and rates", l.Kind, l.DimensionMatch)
		}
	}
	slices.Sort(rates)
	// $2 / $12 / $0.20 and $0.20 / $1.20 / $0.02 per 1M, at 30% more.
	wantRates := []string{
		"gpt-5.6-luna cache_read 0.0000026", "gpt-5.6-luna input 0.000026", "gpt-5.6-luna output 0.000156",
		"gpt-5.6-terra cache_read 0.000026", "gpt-5.6-terra input 0.00026", "gpt-5.6-terra output 0.00156",
	}
	if adds != 143 || long != 65 || !slices.Equal(rates, wantRates) {
		t.Errorf("adds %d (%d for long prompts), rates %q; want 143 (65), %q", adds, long, rates, wantRates)
	}
	if len(p.Prices.LeftAlone) != 0 {
		t.Errorf("left alone: %v, want none", priceKinds(p.Prices.LeftAlone))
	}
	// A price for long prompts stands for no cost: the new costs are the
	// 78 other added prices', at the short rate, without the markup.
	if n := len(p.Costs.Changes); n != 84 {
		t.Errorf("%d cost changes, want 84: 78 new costs and 6 rates", n)
	}
	i := slices.IndexFunc(p.Costs.Changes, func(c CostLine) bool { return c.Model == "gpt-6-luna" && c.TokenType == "cache_write_12h" })
	if i < 0 || !p.Costs.Changes[i].ListUnitCostCents.Equal(decimal.RequireFromString("0.000025")) {
		t.Errorf("gpt-6-luna 12-hour write cost line %d, want one at 0.000025 ($0.25 / 1M, short prompts)", i)
	}

	if _, err := svc.ApplyUpdate(ctx, tenantID, planID, UpdateOptions{}, false, p.Fingerprint); err != nil {
		t.Fatalf("apply: %v", err)
	}
	prices, err := f.pricingSvc.ListPlanPrices(ctx, tenantID, planID)
	if err != nil {
		t.Fatal(err)
	}
	if len(prices) != 224 {
		t.Errorf("%d prices after the update, want the list's 224", len(prices))
	}
	if again, err := svc.PreviewUpdate(ctx, tenantID, planID, UpdateOptions{}); err != nil || !again.UpToDate {
		t.Errorf("preview after the update: up to date %v, %v; want up to date", again.UpToDate, err)
	}
}
