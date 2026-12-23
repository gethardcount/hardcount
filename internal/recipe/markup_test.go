package recipe

import (
	"slices"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/errs"
)

// Taking a list at a markup of 10 twice gives × 1.1 both times, and the
// registry's list keeps its rate.
func TestTakeFromList_RaisesTheRate(t *testing.T) {
	list, err := parseRecipe([]byte(catalogRecipe))
	if err != nil {
		t.Fatal(err)
	}
	dec := decimal.RequireFromString
	for range 2 {
		taken, raised, err := takeFromList(list, nil, dec("10"))
		if err != nil {
			t.Fatal(err)
		}
		if got := raised[0].UnitAmountCents; !got.Equal(dec("0.00033")) {
			t.Errorf("rate %s, want 0.00033", got)
		}
		if a, b := taken.Prices[0].UnitAmountCents, list.Prices[0].UnitAmountCents; !a.Equal(dec("0.0003")) || !b.Equal(dec("0.0003")) {
			t.Errorf("list rates %s and %s after the markup, want 0.0003", a, b)
		}
	}
}

// A markup of 1000 is taken, and 999.99: two decimal places fit every price
// the list has. One whose result a price cannot hold is refused, naming the
// price.
func TestTakeFromList_MarkupsThatFit(t *testing.T) {
	list, _ := loadRegistry(t).Get("ai_models")
	for _, m := range []string{"1000", "999.99"} {
		if _, _, err := takeFromList(list, nil, decimal.RequireFromString(m)); err != nil {
			t.Errorf("markup %s: %v", m, err)
		}
	}
	// 0.00003125 × 1.12345 has 13 decimal places.
	_, _, err := takeFromList(list, nil, decimal.RequireFromString("12.345"))
	if errs.Field(err) != markupKey || !strings.Contains(err.Error(), "tokens price for model=claude-3-haiku, token_type=cache_write_5m") {
		t.Errorf("markup 12.345: %v, want a refusal naming the price", err)
	}
}

// A plan takes the providers named, in the list's order, or every provider
// when none is named.
func TestTakeFromList_ChoosesProviders(t *testing.T) {
	list, _ := loadRegistry(t).Get("ai_models")
	for _, c := range []struct {
		named, taken []string
		prices       int
	}{
		{nil, []string{"anthropic", "openai"}, 359},
		{[]string{"anthropic"}, []string{"anthropic"}, 135},
		{[]string{"openai"}, []string{"openai"}, 224},
		{[]string{"openai", "anthropic"}, []string{"anthropic", "openai"}, 359},
	} {
		taken, raised, err := takeFromList(list, c.named, decimal.Zero)
		if err != nil {
			t.Fatalf("%v: %v", c.named, err)
		}
		if !slices.Equal(taken.Providers, c.taken) || len(taken.Prices) != c.prices || len(raised) != c.prices {
			t.Errorf("%v: took %v with %d prices, want %v with %d", c.named, taken.Providers, len(raised), c.taken, c.prices)
		}
		for _, p := range raised {
			if !slices.Contains(c.taken, p.Provider) {
				t.Errorf("%v: took a %s price", c.named, p.Provider)
				break
			}
		}
	}
	if len(list.Providers) != 2 || len(list.Prices) != 359 {
		t.Errorf("the registry's list has %d providers and %d prices after the choices, want 2 and 359", len(list.Providers), len(list.Prices))
	}
}
