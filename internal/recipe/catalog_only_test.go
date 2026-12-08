package recipe

import (
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// catalogRecipe is the smallest recipe parseRecipe accepts: a meter and a
// plan with one provider's prices (ADR-130 §15). The cases below change one
// line each. Its sequences are written flush with their key, so a price's
// lines sit where a test's replacement looks for them.
const catalogRecipe = `key: catalog_check
version: 1.0.0
name: Catalog check
meters:
  - event_name: tokens
    name: Tokens
    unit: tokens
plans:
  - code: basic
    name: Basic
    currency: USD
    providers:
    - name: acme
      prices:
      - meter: tokens
        dimension_match: { model: m1, token_type: input }
        unit_amount_cents: '0.0003'
      - meter: tokens
        dimension_match: { model: m1, token_type: output }
        unit_amount_cents: '0.0015'
`

// parsedJSON parses y and returns the recipe as its API JSON.
func parsedJSON(t *testing.T, y string) map[string]any {
	t.Helper()
	r, err := parseRecipe([]byte(y))
	if err != nil {
		t.Fatalf("parseRecipe: %v\n%s", err, y)
	}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestParseRecipe_CatalogOnly: a recipe holds meters and plans with their
// prices, and nothing else (ADR-130 §15). Each price names its meter, its
// labels and its rate, and takes its plan's currency.
func TestParseRecipe_CatalogOnly(t *testing.T) {
	got := parsedJSON(t, catalogRecipe)
	plans, _ := got["plans"].([]any)
	if len(plans) != 1 {
		t.Fatalf("plans = %v, want one", got["plans"])
	}
	prices, _ := plans[0].(map[string]any)["prices"].([]any)
	if len(prices) != 2 {
		t.Fatalf("plan prices = %v, want two", plans[0])
	}
	first, _ := prices[0].(map[string]any)
	match, _ := first["dimension_match"].(map[string]any)
	if first["meter"] != "tokens" || first["mode"] != nil || first["unit_amount_cents"] != "0.0003" ||
		match["model"] != "m1" || match["token_type"] != "input" {
		t.Errorf("first price = %v", first)
	}
	for _, gone := range []string{"rating_rules", "pricing_rules", "dunning_policy", "webhook"} {
		if _, ok := got[gone]; ok {
			t.Errorf("a parsed recipe still has %q", gone)
		}
	}
}

// TestParseRecipe_RefusesRemovedSections: the sections a recipe no longer
// has fail the load with an error that names them, instead of installing
// part of what the author wrote. Recipes no longer create a dunning policy
// or a webhook endpoint (ADR-130 §15, approved 2026-10-23).
func TestParseRecipe_RefusesRemovedSections(t *testing.T) {
	if _, err := parseRecipe([]byte(catalogRecipe)); err != nil {
		t.Fatalf("control: the catalog recipe should parse, got %v", err)
	}
	cases := []struct{ name, yaml, want string }{
		{"dunning", catalogRecipe + "dunning:\n  policy:\n    name: Retry\n    retry_days: [1]\n    final_subscription_action: cancel\n    final_invoice_action: none\n", "dunning"},
		{"webhook", catalogRecipe + "webhook:\n  events: [invoice.paid]\n  url_placeholder: 'https://example.com/hook'\n", "webhook"},
		{"rating_rules", catalogRecipe + "rating_rules:\n  - key: r\n    mode: per_unit\n    currency: USD\n    unit_amount_cents: '1'\n", "rating_rules"},
		{"pricing_rules", catalogRecipe + "pricing_rules:\n  - meter: tokens\n    rating_rule: r\n    dimension_match: {}\n    priority: 100\n", "pricing_rules"},
		{"plan meters", strings.Replace(catalogRecipe, "    providers:\n", "    meters: [tokens]\n    providers:\n", 1), "meters"},
		{"plan prices", strings.Replace(catalogRecipe, "    providers:\n    - name: acme\n      prices:\n", "    prices:\n", 1), "providers"},
		{"price priority", strings.Replace(catalogRecipe, "        unit_amount_cents: '0.0003'\n", "        unit_amount_cents: '0.0003'\n        priority: 100\n", 1), "priority"},
		{"price currency", strings.Replace(catalogRecipe, "        unit_amount_cents: '0.0003'\n", "        unit_amount_cents: '0.0003'\n        currency: USD\n", 1), "currency"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseRecipe([]byte(tc.yaml))
			if err == nil {
				t.Fatalf("parseRecipe accepted it:\n%s", tc.yaml)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error should name %q, got %v", tc.want, err)
			}
		})
	}
}

// TestParseRecipe_PricesHaveAWinner: the parser runs the tie check the
// price writer runs (domain.PricesTie), so a recipe whose prices could both
// take one event with the same number of labels fails the load, naming both,
// instead of failing every install with 409 price_conflict. A price on a
// meter the recipe does not declare, an empty label and a label that is not
// a string fail too.
func TestParseRecipe_PricesHaveAWinner(t *testing.T) {
	if _, err := parseRecipe([]byte(catalogRecipe)); err != nil {
		t.Fatalf("control: the catalog recipe should parse, got %v", err)
	}
	moreLabels := strings.Replace(catalogRecipe, "{ model: m1, token_type: output }", "{ model: m1, token_type: input, context_tier: long }", 1)
	if _, err := parseRecipe([]byte(moreLabels)); err != nil {
		t.Fatalf("a price with one more label than another has a winner, got %v", err)
	}
	cases := []struct{ name, from, to, want string }{
		{"two labels each, could both match", "{ model: m1, token_type: output }", "{ model_raw: x, token_type: input }", "model_raw"},
		{"the same labels", "{ model: m1, token_type: output }", "{ token_type: input, model: m1 }", "same labels"},
		{"unknown meter", "      - meter: tokens\n        dimension_match: { model: m1, token_type: output }", "      - meter: calls\n        dimension_match: { model: m1, token_type: output }", "calls"},
		{"empty label value", "{ model: m1, token_type: output }", "{ model: m1, token_type: '' }", "token_type"},
		{"number label value", "{ model: m1, token_type: output }", "{ model: m1, token_type: 5 }", "token_type"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			y := strings.Replace(catalogRecipe, tc.from, tc.to, 1)
			if y == catalogRecipe {
				t.Fatalf("fixture: %q not found", tc.from)
			}
			_, err := parseRecipe([]byte(y))
			if err == nil {
				t.Fatalf("parseRecipe accepted it:\n%s", y)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error should name %q, got %v", tc.want, err)
			}
		})
	}
}

// TestEmbeddedRecipes_CatalogOnly: every built-in recipe holds only the
// sections a recipe has, so none of them creates a dunning policy or a
// webhook endpoint (ADR-130 §15).
func TestEmbeddedRecipes_CatalogOnly(t *testing.T) {
	allowed := map[string]bool{
		"key": true, "version": true, "name": true, "summary": true, "description": true,
		"overridable": true, "meters": true, "plans": true, "replaces": true,
	}
	entries, err := recipeFS.ReadDir("recipes")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		raw, err := recipeFS.ReadFile("recipes/" + e.Name())
		if err != nil {
			t.Fatal(err)
		}
		var top map[string]any
		if err := yaml.Unmarshal(raw, &top); err != nil {
			t.Fatalf("%s: %v", e.Name(), err)
		}
		for k := range top {
			if !allowed[k] {
				t.Errorf("%s has a %q section", e.Name(), k)
			}
		}
	}
}

// TestPreview_ListsTheCatalog: the preview lists what an install creates,
// the meters and each plan with its prices, and nothing else.
func TestPreview_ListsTheCatalog(t *testing.T) {
	svc := NewService(nil, newMemStore(), loadRegistry(t), nil, nil)
	out, err := svc.Preview(t.Context(), "ai_models", nil, nil)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Objects map[string]json.RawMessage `json:"objects"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(raw.Objects))
	for k := range raw.Objects {
		keys = append(keys, k)
	}
	if len(raw.Objects) != 2 || raw.Objects["meters"] == nil || raw.Objects["plans"] == nil {
		t.Fatalf("preview objects = %v, want meters and plans only", keys)
	}
	var plans []struct {
		Prices []struct {
			Meter string `json:"meter"`
		} `json:"prices"`
	}
	if err := json.Unmarshal(raw.Objects["plans"], &plans); err != nil {
		t.Fatal(err)
	}
	if len(plans) != 1 || len(plans[0].Prices) != 216 || plans[0].Prices[0].Meter != "tokens" {
		t.Errorf("preview plans = %.200s, want one plan with the 216 token prices", raw.Objects["plans"])
	}
}

// TestParseRecipe_Providers: a plan's prices sit in provider blocks, each
// named once in lowercase and holding a price, and every price takes its
// block's name. Prices in different blocks still need a winner, since one
// plan holds them all. A list replaces other lists' keys, each once and
// never its own.
func TestParseRecipe_Providers(t *testing.T) {
	second := "    - name: other\n      prices:\n      - meter: tokens\n        dimension_match: { model: m2, token_type: input }\n        unit_amount_cents: '0.0001'\n"
	two := catalogRecipe + second
	r, err := parseRecipe([]byte(two))
	if err != nil {
		t.Fatalf("two providers: %v", err)
	}
	if got := r.Providers; len(got) != 2 || got[0] != "acme" || got[1] != "other" {
		t.Errorf("providers = %v, want acme, other", got)
	}
	if p := r.Plans[0].Prices; len(p) != 3 || p[0].Provider != "acme" || p[2].Provider != "other" {
		t.Errorf("prices = %+v, want two of acme then one of other", p)
	}
	withReplaces := strings.Replace(catalogRecipe, "name: Catalog check\n", "name: Catalog check\nreplaces: [old_a, old_b]\n", 1)
	if r, err := parseRecipe([]byte(withReplaces)); err != nil || len(r.Replaces) != 2 {
		t.Errorf("replaces: %v %v, want old_a and old_b", r.Replaces, err)
	}
	for name, c := range map[string]struct{ yaml, want string }{
		"no providers":          {strings.Replace(catalogRecipe, catalogRecipe[strings.Index(catalogRecipe, "    providers:"):], "    providers: []\n", 1), "no providers"},
		"a name twice":          {catalogRecipe + strings.Replace(second, "name: other", "name: acme", 1), `"acme"`},
		"an uppercase name":     {catalogRecipe + strings.Replace(second, "name: other", "name: Other", 1), `"Other"`},
		"a block with no price": {catalogRecipe + "    - name: other\n      prices: []\n", "no prices"},
		"a tie across blocks":   {catalogRecipe + strings.Replace(second, "{ model: m2, token_type: input }", "{ model: m1, token_type: input }", 1), "same labels"},
		"replaces itself":       {strings.Replace(withReplaces, "[old_a, old_b]", "[catalog_check]", 1), "replaces"},
		"replaces a key twice":  {strings.Replace(withReplaces, "[old_a, old_b]", "[old_a, old_a]", 1), "replaces"},
	} {
		if _, err := parseRecipe([]byte(c.yaml)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: parseRecipe = %v, want a refusal with %s", name, err, c.want)
		}
	}
}
