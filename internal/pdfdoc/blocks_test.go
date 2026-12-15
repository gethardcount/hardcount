package pdfdoc

import (
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
)

func TestReverseChargeSentence(t *testing.T) {
	const (
		gst = "Tax payable on reverse charge basis: YES — recipient is liable to pay GST under section 9(3)/9(4) of the CGST Act."
		vat = "Reverse charge — VAT to be accounted for by the recipient."
	)
	rc := domain.Invoice{TaxFacts: domain.TaxFacts{TaxReverseCharge: true}}
	inTax := rc
	inTax.TaxCountry = "IN"
	cases := []struct {
		name             string
		inv              domain.Invoice
		seller, buyer    string
		lineJurisdiction string
		want             string
	}{
		{"not reverse-charged", domain.Invoice{TaxFacts: domain.TaxFacts{TaxCountry: "IN"}}, "IN", "IN", "", ""},
		{"seller in India", rc, "IN", "US", "", gst},
		{"seller India long form", rc, "India", "", "", gst},
		{"buyer in India", rc, "DE", "IN", "", gst},
		{"buyer India long form", rc, "", "India", "", gst},
		{"tax reported under India", inTax, "US", "US", "", gst},
		{"a line taxed in an Indian state", rc, "US", "US", "IN-MH", gst},
		{"a line taxed in India", rc, "US", "US", "IN", gst},
		{"EU seller and buyer", rc, "DE", "FR", "", vat},
		{"US seller and buyer", rc, "US", "US", "", vat},
		{"nothing known", rc, "", "", "", vat},
	}
	for _, c := range cases {
		lines := []domain.InvoiceLineItem{{TaxJurisdiction: c.lineJurisdiction}}
		if got := ReverseChargeSentence(c.inv, c.seller, c.buyer, lines); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
