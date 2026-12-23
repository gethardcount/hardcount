package recipe

import (
	"strings"
	"testing"
)

// catalogRecipe is the smallest price list parseRecipe accepts: a meter and
// one provider's prices. The cases below change one line each. Its sequences
// are written flush with their key, so a price's lines sit where a test's
// replacement looks for them.
const catalogRecipe = `key: catalog_check
version: 1.0.0
name: Catalog check
meters:
  - event_name: tokens
    name: Tokens
    unit: tokens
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

// TestParseRecipe_PricesHaveAWinner: the parser runs the tie check the
// price writer runs (domain.PricesTie), so a recipe whose prices could both
// take one event with the same number of labels fails the load, naming both,
// instead of failing every plan made from it with 409 price_conflict. A price on a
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
		{"unknown meter", "  - meter: tokens\n    dimension_match: { model: m1, token_type: output }", "  - meter: calls\n    dimension_match: { model: m1, token_type: output }", "calls"},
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

// TestParseRecipe_Providers: a list's prices sit in provider blocks, each
// named once in lowercase and holding a price, and every price takes its
// block's name. Prices in different blocks still need a winner, since one
// plan can hold them all.
func TestParseRecipe_Providers(t *testing.T) {
	second := "- name: other\n  prices:\n  - meter: tokens\n    dimension_match: { model: m2, token_type: input }\n    unit_amount_cents: '0.0001'\n"
	r, err := parseRecipe([]byte(catalogRecipe + second))
	if err != nil {
		t.Fatalf("two providers: %v", err)
	}
	if got := r.Providers; len(got) != 2 || got[0] != "acme" || got[1] != "other" {
		t.Errorf("providers = %v, want acme, other", got)
	}
	if p := r.Prices; len(p) != 3 || p[0].Provider != "acme" || p[2].Provider != "other" {
		t.Errorf("prices = %+v, want two of acme then one of other", p)
	}
	for name, c := range map[string]struct{ yaml, want string }{
		"no providers":          {catalogRecipe[:strings.Index(catalogRecipe, "providers:")], "no providers"},
		"a name twice":          {catalogRecipe + strings.Replace(second, "name: other", "name: acme", 1), `"acme"`},
		"an uppercase name":     {catalogRecipe + strings.Replace(second, "name: other", "name: Other", 1), `"Other"`},
		"a block with no price": {catalogRecipe + "- name: other\n  prices: []\n", "no prices"},
		"a tie across blocks":   {catalogRecipe + strings.Replace(second, "{ model: m2, token_type: input }", "{ model: m1, token_type: input }", 1), "same labels"},
	} {
		if _, err := parseRecipe([]byte(c.yaml)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: parseRecipe = %v, want a refusal with %s", name, err, c.want)
		}
	}
}
