package recipe

import (
	"strings"
	"testing"

	"github.com/shopspring/decimal"
)

// TestMarkUp_RaisesEveryShape renders a recipe with a graduated and a package
// price twice at a markup of 10: each tier's rate and the package amount are
// × 1.1 both times, the bounds and sizes stay, and the parsed recipe keeps
// its list amounts.
func TestMarkUp_RaisesEveryShape(t *testing.T) {
	y := strings.Replace(
		withPrice("        mode: graduated\n        tiers:\n          - { up_to: 1000, unit_amount_cents: '0.0003' }\n          - { up_to: null, unit_amount_cents: '0.0002' }\n"),
		"        mode: per_unit\n        unit_amount_cents: '0.0015'\n",
		"        mode: package\n        package_size: 1000\n        package_amount_cents: '1.5'\n", 1)
	r, err := parseRecipe([]byte(y))
	if err != nil {
		t.Fatalf("parseRecipe: %v", err)
	}
	dec := decimal.RequireFromString
	for range 2 {
		out, err := renderRecipe(r, map[string]any{markupKey: "10"})
		if err != nil {
			t.Fatalf("renderRecipe: %v", err)
		}
		graduated, pkg := out.Plans[0].Prices[0], out.Plans[0].Prices[1]
		tiers := graduated.Tiers
		if len(tiers) != 2 || !tiers[0].UnitAmountCents.Equal(dec("0.00033")) || !tiers[1].UnitAmountCents.Equal(dec("0.00022")) ||
			tiers[0].UpTo == nil || *tiers[0].UpTo != 1000 || tiers[1].UpTo != nil {
			t.Errorf("tiers %+v, want 0.00033 up to 1000, then 0.00022", tiers)
		}
		if pkg.PackageSize != 1000 || !pkg.PackageAmountCents.Equal(dec("1.65")) {
			t.Errorf("package %d for %s, want 1000 for 1.65", pkg.PackageSize, pkg.PackageAmountCents)
		}
	}
	if listed := r.Plans[0].Prices; !listed[0].Tiers[0].UnitAmountCents.Equal(dec("0.0003")) || !listed[1].PackageAmountCents.Equal(dec("1.5")) {
		t.Error("the render changed the parsed recipe's amounts")
	}
}
