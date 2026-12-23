package pricelist

import (
	"strings"
	"testing"
)

// withPrice returns catalogList with its first price's shape replaced by
// shape (YAML lines indented for a price).
func withPrice(shape string) string {
	return strings.Replace(catalogList, "    unit_amount_cents: '0.0003'\n", shape, 1)
}

// TestParseList_RejectsUnknownKey: a misspelled key must fail the load,
// not decode to the field's zero value.
func TestParseList_RejectsUnknownKey(t *testing.T) {
	if _, err := parseList([]byte(catalogList)); err != nil {
		t.Fatalf("control: catalog list should parse, got %v", err)
	}

	cases := []struct {
		name, from, to string
	}{
		{"top level", "name: Catalog check", "nmae: Catalog check"},
		{"meter", "unit: tokens", "unti: tokens"},
		{"provider", "- name: acme", "- nmae: acme"},
		{"price", "unit_amount_cents: '0.0003'", "unit_amount_cent: '0.0003'"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			typo := strings.Replace(catalogList, tc.from, tc.to, 1)
			if typo == catalogList {
				t.Fatalf("fixture: %q not found in catalogList", tc.from)
			}
			badKey := strings.TrimPrefix(strings.SplitN(tc.to, ":", 2)[0], "- ")
			_, err := parseList([]byte(typo))
			if err == nil {
				t.Fatalf("parseList accepted unknown key %q", badKey)
			}
			if !strings.Contains(err.Error(), badKey) {
				t.Errorf("error should name %q, got %v", badKey, err)
			}
		})
	}
}

// TestParseList_PriceShapes: a list's price bills one rate per unit,
// unit_amount_cents, a decimal, and must have one.
func TestParseList_PriceShapes(t *testing.T) {
	if _, err := parseList([]byte(withPrice("    unit_amount_cents: '0.0035'\n"))); err != nil {
		t.Errorf("a decimal rate: %v, want it to parse", err)
	}
	if _, err := parseList([]byte(withPrice(""))); err == nil {
		t.Error("no rate: parsed, want the load to fail")
	}
}
