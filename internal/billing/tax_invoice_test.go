package billing

import (
	"slices"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tax"
)

// Stripe Tax is asked to tax the prices the operator entered, in the terms the
// invoice was priced in, and each line keeps its price. Two lines of 120.00
// and 60.00 at 20%: with tax included the invoice is 150.00 and 30.00 of tax;
// without, 180.00 and 36.00. The fake answers over HTTP, so the real provider
// builds the request and reads the response.
func TestTaxInvoice_StripeTaxesThePricesEntered(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		inclusive            bool
		subtotal, tax, total int64
		lines                []lineWant
	}{
		{"tax included", true, 15000, 3000, 18000, []lineWant{{12000, 2000, 12000}, {6000, 1000, 6000}}},
		{"before tax", false, 18000, 3600, 21600, []lineWant{{12000, 2400, 14400}, {6000, 1200, 7200}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, calcs := newStripeTaxFake(t, 2000), &recordingCalcs{}
			e := &Engine{
				// The account's setting now is the other one: the invoice's own decides.
				settings:     &taxSettings{provider: "stripe_tax", name: "VAT", inclusive: !tc.inclusive},
				taxProviders: stubResolver(tax.NewStripeTaxProvider(fake)),
				taxCalcStore: calcs,
				profiles: &taxProfiles{profiles: map[string]domain.CustomerBillingProfile{
					"cus_1": {CustomerID: "cus_1", Country: "GB", PostalCode: "SW1A 1AA"},
				}},
			}
			inv := domain.Invoice{ID: "inv_1", TenantID: "t1", CustomerID: "cus_1", Currency: "USD", Status: domain.InvoiceDraft,
				BillingReason: domain.BillingReasonManual, SubtotalCents: 18000, TotalAmountCents: 18000, TaxInclusive: tc.inclusive}
			lines := []domain.InvoiceLineItem{
				{ID: "li_1", Quantity: 1, UnitAmountCents: 12000, AmountCents: 12000, TotalAmountCents: 12000},
				{ID: "li_2", Quantity: 1, UnitAmountCents: 6000, AmountCents: 6000, TotalAmountCents: 6000},
			}

			got, err := e.TaxInvoice(postgres.WithLivemode(t.Context(), false), "t1", inv, lines)
			if err != nil {
				t.Fatal(err)
			}
			reqs := fake.Requests()
			if len(reqs) != 1 || !slices.Equal(reqs[0].Amounts, []int64{12000, 6000}) || reqs[0].Inclusive != tc.inclusive {
				t.Errorf("Stripe was asked %+v, want one request for 12000 and 6000, tax included %v", reqs, tc.inclusive)
			}
			if got.SubtotalCents != tc.subtotal || got.DiscountCents != 0 || got.TaxAmountCents != tc.tax || got.TotalAmountCents != tc.total {
				t.Errorf("subtotal/discount/tax/total = %d/%d/%d/%d, want %d/0/%d/%d", got.SubtotalCents, got.DiscountCents, got.TaxAmountCents, got.TotalAmountCents, tc.subtotal, tc.tax, tc.total)
			}
			var stored []lineWant
			for _, li := range got.Lines {
				stored = append(stored, lineWant{li.AmountCents, li.TaxAmountCents, li.TotalAmountCents})
			}
			if !slices.Equal(stored, tc.lines) {
				t.Errorf("lines (amount, tax, total) = %v, want %v", stored, tc.lines)
			}
			if got.Buyer.PostalCode != "SW1A 1AA" || !slices.Equal(calcs.invoiceIDs, []string{"inv_1"}) {
				t.Errorf("buyer %+v, calculation rows for %v; want the profile taxed and one row for inv_1", got.Buyer, calcs.invoiceIDs)
			}
		})
	}
}

// lineWant is one line: amount, tax and total.
type lineWant struct{ amount, tax, total int64 }
