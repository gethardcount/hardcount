package domain

import "testing"

// TestInvoiceFinalizationStatus locks in the rule every engine invoice
// writer shares: a draft while the tax is pending, finalized otherwise. A
// finalized invoice with pending tax would carry TaxAmountCents=0 as if it
// were the real amount.
func TestInvoiceFinalizationStatus(t *testing.T) {
	cases := []struct {
		name      string
		taxStatus InvoiceTaxStatus
		want      InvoiceStatus
	}{
		{"tax ok → finalized", InvoiceTaxOK, InvoiceFinalized},
		{"tax pending → draft", InvoiceTaxPending, InvoiceDraft},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := InvoiceFinalizationStatus(tc.taxStatus); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
