package recipe

import (
	"strings"
	"testing"
)

// withPrice returns catalogRecipe with its first price's shape replaced by
// shape (YAML lines indented for a price).
func withPrice(shape string) string {
	return strings.Replace(catalogRecipe, "        unit_amount_cents: '0.0003'\n", shape, 1)
}

// TestParseRecipe_RefusesABadChoice: a file that declares the built-in
// markup_percent, or a default its own rules refuse, fails the load, not
// every render.
func TestParseRecipe_RefusesABadChoice(t *testing.T) {
	choice := func(lines string) string {
		return strings.Replace(catalogRecipe, "name: Catalog check\n", "name: Catalog check\noverridable:\n"+lines, 1)
	}
	for name, yaml := range map[string]string{
		"built in":           choice("  - key: markup_percent\n    type: decimal\n    default: '0'\n"),
		"default not listed": choice("  - key: currency\n    type: string\n    default: JPY\n    enum: [USD, EUR]\n"),
		"default not text":   choice("  - key: rate\n    type: decimal\n    default: 5\n"),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseRecipe([]byte(yaml)); err == nil {
				t.Fatalf("parseRecipe accepted it:\n%s", yaml)
			}
		})
	}
}

// TestParseRecipe_RejectsUnknownKey: a misspelled key must fail the load,
// not decode to the field's zero value.
func TestParseRecipe_RejectsUnknownKey(t *testing.T) {
	if _, err := parseRecipe([]byte(catalogRecipe)); err != nil {
		t.Fatalf("control: catalog recipe should parse, got %v", err)
	}

	cases := []struct {
		name, from, to string
	}{
		{"top level", "name: Catalog check", "nmae: Catalog check"},
		{"meter", "unit: tokens", "unti: tokens"},
		{"plan", "currency: USD", "curency: USD"},
		{"price", "unit_amount_cents: '0.0003'", "unit_amount_cent: '0.0003'"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			typo := strings.Replace(catalogRecipe, tc.from, tc.to, 1)
			if typo == catalogRecipe {
				t.Fatalf("fixture: %q not found in catalogRecipe", tc.from)
			}
			badKey := strings.SplitN(tc.to, ":", 2)[0]
			_, err := parseRecipe([]byte(typo))
			if err == nil {
				t.Fatalf("parseRecipe accepted unknown key %q", badKey)
			}
			if !strings.Contains(err.Error(), badKey) {
				t.Errorf("error should name %q, got %v", badKey, err)
			}
		})
	}
}

// TestParseRecipe_PriceShapes: a recipe's price bills one rate per unit,
// unit_amount_cents, a decimal, and must have one.
func TestParseRecipe_PriceShapes(t *testing.T) {
	if _, err := parseRecipe([]byte(withPrice("        unit_amount_cents: '0.0035'\n"))); err != nil {
		t.Errorf("a decimal rate: %v, want it to parse", err)
	}
	if _, err := parseRecipe([]byte(withPrice(""))); err == nil {
		t.Error("no rate: parsed, want the load to fail")
	}
}

// TestParseRecipe_OnePlan: a recipe makes one plan, so the install's "new
// customers get this plan" names one. A file with none or two fails the load.
func TestParseRecipe_OnePlan(t *testing.T) {
	plan := catalogRecipe[strings.Index(catalogRecipe, "  - code: basic"):]
	for name, yaml := range map[string]string{
		"no plan":   strings.Replace(catalogRecipe, "plans:\n"+plan, "plans: []\n", 1),
		"two plans": catalogRecipe + strings.Replace(plan, "code: basic", "code: pro", 1),
	} {
		if _, err := parseRecipe([]byte(yaml)); err == nil || !strings.Contains(err.Error(), "want one") {
			t.Errorf("%s: parseRecipe = %v, want the load to fail with \"want one\"", name, err)
		}
	}
}
