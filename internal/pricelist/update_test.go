package pricelist

import (
	"slices"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
)

// Each plan price falls in one line of the preview, by its record and the
// list. The list's prices are at list rates in all and doubled (a markup of
// 100%) in taken, which holds the Anthropic ones only.
func TestPriceUpdates_SortsEachPrice(t *testing.T) {
	d := decimal.RequireFromString
	listed := func(provider, model, rate string) domain.PriceListPrice {
		return domain.PriceListPrice{Meter: "tokens", Provider: provider,
			DimensionMatch: map[string]string{"model": model, "token_type": "input"},
			PriceShape:     domain.PriceShape{UnitAmountCents: d(rate)}}
	}
	var all, taken []domain.PriceListPrice
	for _, m := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"} {
		all = append(all, listed("anthropic", m, "0.001"))
		taken = append(taken, listed("anthropic", m, "0.002"))
	}
	all = append(all, listed("openai", "o", "0.001"))

	onPlan := func(id string, match map[string]string, rate string, removed bool) domain.PlanPriceLatest {
		p := domain.PlanPriceLatest{PlanPrice: domain.PlanPrice{ID: id, MeterID: "mtr", DimensionMatch: match}, Removed: removed}
		if !removed {
			p.UnitAmountCents = d(rate)
		}
		return p
	}
	input := func(model string) map[string]string { return map[string]string{"model": model, "token_type": "input"} }
	plan := []domain.PlanPriceLatest{
		onPlan("pa", input("a"), "0.001", false),                                      // as written: takes the list's rate
		onPlan("pb", input("b"), "0.0015", false),                                     // edited
		onPlan("pc", input("c"), "0.0015", false),                                     // never written
		onPlan("pd", input("d"), "", true),                                            // written, then removed
		onPlan("pe", input("e"), "0.002", false),                                      // edited to the list's rate: recorded, no line
		onPlan("pg", map[string]string{"model": "g", "region": "eu"}, "0.003", false), // ties with g
		onPlan("ph", input("h"), "", true),                                            // added by hand, then removed: left alone
		onPlan("po", input("o"), "0.001", false),                                      // OpenAI, not taken
		onPlan("px", input("x"), "0.001", false),                                      // written; the list no longer has it
		onPlan("py", input("y"), "0.001", false),                                      // a person's, not in the list: not listed
		onPlan("pi", input("i"), "0.002", false),                                      // the list's rate, as written: not listed
	}
	written := map[string]decimal.Decimal{"pa": d("0.001"), "pb": d("0.001"), "pd": d("0.001"), "pe": d("0.001"), "px": d("0.001"), "pi": d("0.002")}

	got, atListRate := priceUpdates(all, taken, map[string]string{"tokens": "mtr"}, plan, written)
	lines := func(ls []PriceLine) []string {
		var out []string
		for _, l := range ls {
			out = append(out, l.Kind+" "+l.DimensionMatch["model"]+" "+l.PriceID+" "+l.TiesWith)
		}
		return out
	}
	if want := []string{"rate a pa ", "add f  "}; !slices.Equal(lines(got.Changes), want) {
		t.Errorf("changes = %q, want %q", lines(got.Changes), want)
	}
	if want := []string{"edited b pb ", "set_by_hand c pc ", "removed d pd ", "ties g  pg", "removed h ph ", "provider_not_taken o po ", "gone_from_list x px "}; !slices.Equal(lines(got.LeftAlone), want) {
		t.Errorf("left alone = %q, want %q", lines(got.LeftAlone), want)
	}
	if len(atListRate) != 1 || !atListRate["pe"].Equal(d("0.002")) {
		t.Errorf("at the list's rate, not recorded = %v, want pe at 0.002", atListRate)
	}
	if l := got.Changes[0]; !l.UnitAmountCents.Equal(d("0.001")) || !l.ListUnitAmountCents.Equal(d("0.002")) {
		t.Errorf("rate line: %v to %v, want 0.001 to the list's 0.002", l.UnitAmountCents, l.ListUnitAmountCents)
	}
}

// A cost is the list's when its rate is the one the list last wrote, or the
// list's rate now. Any other is a person's and left alone. Every cost to save is in writes, in the
// list's order, with the cost as read.
func TestCostUpdates_SortsEachCost(t *testing.T) {
	d := decimal.RequireFromString
	list := []listCost{
		{"anthropic", "a", "input", d("0.001")},
		{"anthropic", "b", "input", d("0.001")},
		{"anthropic", "c", "input", d("0.001")},
		{"anthropic", "d", "input", d("0.001")},
		{"anthropic", "e", "input", d("0.001")},
		{"anthropic", "f", "input", d("0.001")},
	}
	have := func(model, rate, written string) domain.ProviderCostRate {
		c := domain.ProviderCostRate{Provider: "anthropic", Model: model, TokenType: "input", UnitCostCents: d(rate)}
		if written != "" {
			c.ListUnitCostCents = decimal.NewNullDecimal(d(written))
		}
		return c
	}
	got, writes := costUpdates(list, []domain.ProviderCostRate{
		have("b", "0.0008", "0.0008"), // as written
		have("c", "0.0009", "0.0008"), // edited
		have("d", "0.0009", ""),       // typed before the list wrote it
		have("e", "0.001", ""),        // typed at the list's rate: saved, no line
		have("f", "0.001", "0.001"),   // the list's rate, as written: not listed
	})
	lines := func(ls []CostLine) []string {
		var out []string
		for _, l := range ls {
			out = append(out, l.Kind+" "+l.Model)
		}
		return out
	}
	if want := []string{"add a", "rate b"}; !slices.Equal(lines(got.Changes), want) {
		t.Errorf("changes = %q, want %q", lines(got.Changes), want)
	}
	if want := []string{"edited c", "set_by_hand d"}; !slices.Equal(lines(got.LeftAlone), want) {
		t.Errorf("left alone = %q, want %q", lines(got.LeftAlone), want)
	}
	var saves []string
	for _, w := range writes {
		before := "none"
		if w.before != nil {
			before = w.before.UnitCostCents.String()
		}
		saves = append(saves, w.cost.Model+" "+before+" to "+w.cost.UnitCostCents.String())
	}
	if want := []string{"a none to 0.001", "b 0.0008 to 0.001", "e 0.001 to 0.001"}; !slices.Equal(saves, want) {
		t.Errorf("costs to save = %q, want %q", saves, want)
	}
}

// The ai_models list gives one cost per provider, model and token type,
// under anthropic and openai only. A model priced by prompt length costs
// its price for short prompts, and an embedding model's is an input cost.
func TestListCosts_AIModels(t *testing.T) {
	list, _ := loadRegistry(t).Get("ai_models")
	prices := list.Prices
	costs := listCosts(prices)
	seen := map[listCost]bool{}
	for _, c := range costs {
		key := listCost{provider: c.provider, model: c.model, tokenType: c.tokenType}
		if seen[key] || c.model == "" || c.tokenType == "" || (c.provider != "anthropic" && c.provider != "openai") {
			t.Errorf("cost %+v: a repeat, an empty label or another provider", c)
		}
		seen[key] = true
		if c.model == "claude-haiku-5.5" && c.tokenType == "input" && !c.rate.Equal(decimal.RequireFromString("0.00001")) {
			t.Errorf("Haiku 5.5 input cost %s, want 0.00001 (prompts up to 100,000 tokens)", c.rate)
		}
		if c.model == "gpt-5.6-sol" && c.tokenType == "input" && !c.rate.Equal(decimal.RequireFromString("0.0005")) {
			t.Errorf("gpt-5.6-sol input cost %s, want 0.0005 (prompts up to 272,000 tokens)", c.rate)
		}
		if c.model == "text-embedding-3-small" && c.tokenType != "input" {
			t.Errorf("embedding cost under token type %q, want input", c.tokenType)
		}
	}
	long := 0
	for _, p := range prices {
		if strings.HasPrefix(p.DimensionMatch["context_tier"], "prompt_over_") {
			long++
		}
	}
	if long != 70 {
		t.Errorf("%d prices for long prompts, want 70: Haiku 5.5's 5 and OpenAI's 65", long)
	}
	if want := len(prices) - long; len(costs) != want {
		t.Errorf("%d costs, want %d: every price but those for long prompts", len(costs), want)
	}
}
