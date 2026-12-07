package recipe

import (
	"testing"

	"github.com/shopspring/decimal"
)

// TestMarkUp_RaisesTheRate renders a recipe twice at a markup of 10: the
// rate is × 1.1 both times, and the parsed recipe keeps its list rate.
func TestMarkUp_RaisesTheRate(t *testing.T) {
	r, err := parseRecipe([]byte(withPrice("        unit_amount_cents: '0.0003'\n")))
	if err != nil {
		t.Fatalf("parseRecipe: %v", err)
	}
	dec := decimal.RequireFromString
	for range 2 {
		out, err := renderRecipe(r, map[string]any{markupKey: "10"})
		if err != nil {
			t.Fatalf("renderRecipe: %v", err)
		}
		if got := out.Plans[0].Prices[0].UnitAmountCents; !got.Equal(dec("0.00033")) {
			t.Errorf("rate %s, want 0.00033", got)
		}
	}
	if got := r.Plans[0].Prices[0].UnitAmountCents; !got.Equal(dec("0.0003")) {
		t.Errorf("the render changed the parsed recipe's rate to %s", got)
	}
}
