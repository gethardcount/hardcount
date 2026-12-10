package domain

import (
	"encoding/json"
	"testing"
)

// The API says how a note's tax reaches Stripe Tax, derived from what is
// stored, and keeps the note's other fields. The split itself is not shown.
func TestCreditNote_TaxReversalModeOnTheWire(t *testing.T) {
	for _, tc := range []struct {
		cn   CreditNote
		want string
	}{
		{CreditNote{ID: "cn_1", TaxReversalPending: true, TaxLines: []CreditNoteTaxLine{{LineID: "tax_li_a", AmountCents: 9}}}, TaxReversalLines},
		{CreditNote{ID: "cn_1", TaxReversalPending: true}, TaxReversalFlat},
		{CreditNote{ID: "cn_1", TaxTransactionID: "tax_rev"}, TaxReversalFlat},
		{CreditNote{ID: "cn_1"}, TaxReversalNone},
	} {
		b, err := json.Marshal(tc.cn)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var got map[string]any
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got["tax_reversal_mode"] != tc.want || got["id"] != "cn_1" {
			t.Errorf("%s: tax_reversal_mode %v, id %v; want %s, cn_1", b, got["tax_reversal_mode"], got["id"], tc.want)
		}
		for _, hidden := range []string{"tax_lines", "TaxLines"} {
			if _, ok := got[hidden]; ok {
				t.Errorf("%s: shows %s", b, hidden)
			}
		}
	}
}
