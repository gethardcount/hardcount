package domain_test

import (
	"encoding/json"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
)

// A price written in the API's words and priced by the one function every
// rating path calls (domain.ComputeAmountCents): quantity ×
// unit_amount_cents. A line rounds once, half to even, to whole cents. Each
// expected amount is worked out by hand in its comment.

// priceShape decodes a price from the API's JSON words.
func priceShape(t *testing.T, raw string) domain.PriceShape {
	t.Helper()
	var r domain.PriceShape
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return r
}

func TestPriceShape_BillsItsGolden(t *testing.T) {
	type bill struct {
		qty  string
		want int64
	}
	cases := []struct {
		name  string
		price string
		bills []bill
	}{
		{
			name:  "per_unit at a decimal rate",
			price: `{"unit_amount_cents":"0.0035"}`,
			bills: []bill{
				{"0", 0},
				{"1", 0},          // 0.0035
				{"143", 1},        // 0.5005
				{"1000", 4},       // 3.5, half to even
				{"3000", 10},      // 10.5, half to even
				{"1234.5", 4},     // 4.32075
				{"1000000", 3500}, // $35.00 a million
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rule := priceShape(t, tc.price)
			for _, b := range tc.bills {
				got, err := domain.ComputeAmountCents(rule, decimal.RequireFromString(b.qty))
				if err != nil {
					t.Errorf("%s units: %v", b.qty, err)
					continue
				}
				if got != b.want {
					t.Errorf("%s units: %d cents, want %d", b.qty, got, b.want)
				}
			}
		})
	}
}
