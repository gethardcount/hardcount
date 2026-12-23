package recipe

import (
	"strings"
	"testing"
)

// A recipe's rates take the same limits as a rate sent to the prices API
// (domain.CheckRate), checked when the recipe loads, so a list never
// fails when a plan is made from it on a rate.
//
// Mutation-verify: drop the domain.CheckRate call in parseRate → the
// refused cases go red.
func TestParseRecipe_RatesTakeTheRequestLimits(t *testing.T) {
	shape := func(rate string) string { return "    unit_amount_cents: '" + rate + "'\n" }
	for _, rate := range []string{"0.000000000001", "999999999999999999.999999999999", "0"} {
		if _, err := parseRecipe([]byte(withPrice(shape(rate)))); err != nil {
			t.Errorf("%s refused: %v", rate, err)
		}
	}
	for _, rate := range []string{"0.0000000000001", "1000000000000000000", "-1", "1e9999999999"} {
		_, err := parseRecipe([]byte(withPrice(shape(rate))))
		if err == nil || !strings.Contains(err.Error(), "unit_amount_cents") {
			t.Errorf("%s: err = %v, want a refusal naming unit_amount_cents", rate, err)
		}
	}
}
