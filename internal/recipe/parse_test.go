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

// TestParseRecipe_RefusesRemovedMeterFields: a meter is named by event_name,
// not key, and usage is summed, so neither a meter nor a price has an aggregation
// (ADR-130 §2). A recipe that still uses one fails the load, so it is never
// ignored.
func TestParseRecipe_RefusesRemovedMeterFields(t *testing.T) {
	for name, yaml := range map[string]string{
		"meter key":         strings.Replace(catalogRecipe, "  - event_name: tokens", "  - key: tokens", 1),
		"price aggregation": withPrice("        unit_amount_cents: '0.0003'\n        aggregation_mode: sum\n"),
		"meter aggregation": strings.Replace(catalogRecipe, "    unit: tokens\n", "    unit: tokens\n    aggregation: sum\n", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseRecipe([]byte(yaml)); err == nil {
				t.Fatalf("parseRecipe accepted it:\n%s", yaml)
			}
		})
	}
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
// unit_amount_cents, and must have one. A price that still has a mode, tiers
// or a package, or an older word, fails the load, so it is never ignored.
func TestParseRecipe_PriceShapes(t *testing.T) {
	if _, err := parseRecipe([]byte(withPrice("        unit_amount_cents: '0.0035'\n"))); err != nil {
		t.Errorf("a decimal rate: %v, want it to parse", err)
	}
	for name, shape := range map[string]string{
		"no rate":              "",
		"mode":                 "        mode: per_unit\n        unit_amount_cents: '1'\n",
		"tiers":                "        unit_amount_cents: '1'\n        tiers:\n          - {up_to: null, unit_amount_cents: '1'}\n",
		"package_size":         "        unit_amount_cents: '1'\n        package_size: 100\n",
		"package_amount_cents": "        unit_amount_cents: '1'\n        package_amount_cents: '1'\n",
		"flat_amount_cents":    "        flat_amount_cents: '1'\n",
	} {
		if _, err := parseRecipe([]byte(withPrice(shape))); err == nil {
			t.Errorf("%s: parsed, want the load to fail", name)
		}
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
