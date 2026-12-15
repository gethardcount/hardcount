package invoice

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/testutil/pdftest"
)

// TestRenderPDF_WholeFileUnchanged checks each case's whole PDF against a
// recorded sha256, so a change to any line, fill, color or position fails, not
// only a change to the text. It renders inside synctest.Test, whose clock
// reads 2000-01-01 00:00 UTC, so the footer's "Generated on" time is fixed;
// nothing else varies between runs.
//
// The credit note's test of the same name has the same three cases. Moving
// code into a layout both renderers share must change none of the six hashes.
//
// When a hash changes on purpose (a layout change, a gopdf or font upgrade),
// write out to a file and look at it, copy the new hash into want, and say
// why in the PR.
func TestRenderPDF_WholeFileUnchanged(t *testing.T) {
	cases := []struct {
		name  string
		pages int    // page count the case's name promises
		mark  string // watermark on every page, or none
		want  string
		build func() (domain.Invoice, []domain.InvoiceLineItem, BillToInfo, []CreditNoteInfo, CompanyInfo)
	}{
		{name: "one page, paid", pages: 1, want: "7237ed957cde5241b9791e02329d897e596054345d7f7b1419685befcf62a59a", build: fullInvoice},
		{name: "draft over pages", pages: 2, mark: "DRAFT", want: "3ba30c370cecbd66f227a6ddda2ede5ce2632d0633e7cd34128d221ff0104fe1", build: func() (domain.Invoice, []domain.InvoiceLineItem, BillToInfo, []CreditNoteInfo, CompanyInfo) {
			inv, items := longInvoice(60, domain.InvoiceDraft)
			for i := 0; i < len(items); i += 7 {
				items[i].Description = fmt.Sprintf("Usage line %02d: a description long enough to wrap onto a second line inside its column", i+1)
			}
			return inv, items, BillToInfo{Name: "Acme Corp"}, nil, CompanyInfo{Name: "Seller Ltd"}
		}},
		{name: "voided over pages", pages: 2, mark: "VOID", want: "662f3b6e3e66bd91be56b40d16a5edc36039bce12ab963b6e3992c50d6f0c07c", build: func() (domain.Invoice, []domain.InvoiceLineItem, BillToInfo, []CreditNoteInfo, CompanyInfo) {
			// Reverse charge with no tax: the zero tax row and India's legend.
			// Voided after issue, so it has the issue copy; RenderPDF reads only
			// whether it is there.
			inv, items := longInvoice(60, domain.InvoiceVoided)
			voided := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)
			inv.VoidedAt = &voided
			inv.BillToSnapshot = &domain.DocumentBillTo{DisplayName: "Acme Corp"}
			inv.TaxName, inv.TaxReverseCharge, inv.TaxCountry = "GST", true, "IN"
			return inv, items, BillToInfo{Name: "Acme Corp"}, nil, CompanyInfo{Name: "Seller Ltd"}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				inv, items, bt, cns, company := c.build()
				render := func() []byte {
					out, err := RenderPDF(context.Background(), inv, items, bt, cns, company)
					if err != nil {
						t.Fatalf("render: %v", err)
					}
					return out
				}
				out := render()
				if string(render()) != string(out) {
					t.Fatal("two renders of one invoice differ")
				}
				pages := pdftest.Read(t, out)
				if len(pages) != c.pages {
					t.Fatalf("%d pages, want %d", len(pages), c.pages)
				}
				for i, p := range pages {
					if c.mark != "" && !p.Has(c.mark) {
						t.Errorf("page %d has no %s watermark", i+1, c.mark)
					}
				}
				sum := sha256.Sum256(out)
				if got := hex.EncodeToString(sum[:]); got != c.want {
					t.Errorf("PDF sha256 = %s, want %s: the file changed; if meant, see the test's doc comment", got, c.want)
				}
			})
		})
	}
}

// fullInvoice is a one-page paid invoice with these blocks on: a brand color,
// the seller's tax ID, a bill-to address and tax ID, a period, every quantity
// shape (fractional, nominal sub-cent rate, seats, add-on units, zero), tax by
// jurisdiction, a product-exempt line and a tax-exempt reason, a discount, a
// credit note before payment and one after with its tax, prepaid credits,
// the amount paid, a memo, the seller's footer text and a support link.
func fullInvoice() (domain.Invoice, []domain.InvoiceLineItem, BillToInfo, []CreditNoteInfo, CompanyInfo) {
	issued := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	due := issued.AddDate(0, 0, 30)
	paid := time.Date(2026, 4, 3, 0, 0, 0, 0, time.UTC)
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	nominal := decimal.RequireFromString("0.0003")
	items := []domain.InvoiceLineItem{
		{LineType: domain.LineTypeUsage, Description: "GPU hours", Quantity: 1, QuantityDecimal: decimal.RequireFromString("1.5"), UnitAmountCents: 667, AmountCents: 1000, TaxRate: 19, TaxAmountCents: 190, TotalAmountCents: 1190, Currency: "EUR", TaxJurisdiction: "DE", BillingPeriodStart: &start, BillingPeriodEnd: &issued},
		{LineType: domain.LineTypeUsage, Description: "Tokens (tokens)", MeterUnit: "tokens", Quantity: 6000000, QuantityDecimal: decimal.NewFromInt(6000000), AmountCents: 1800, TaxRate: 20, TaxAmountCents: 360, TotalAmountCents: 2160, Currency: "EUR", TaxJurisdiction: "FR", NominalUnitAmountDecimal: &nominal, BillingPeriodStart: &start, BillingPeriodEnd: &issued},
		{LineType: domain.LineTypeBaseFee, Description: "Pro plan", Quantity: 3, UnitAmountCents: 1000, AmountCents: 3000, TaxRate: 19, TaxAmountCents: 570, TotalAmountCents: 3570, Currency: "EUR", TaxJurisdiction: "DE", BillingPeriodStart: &start, BillingPeriodEnd: &issued},
		{LineType: domain.LineTypeAddOn, Description: "Onboarding credits", Quantity: 1500, UnitAmountCents: 2, AmountCents: 3000, TotalAmountCents: 3000, Currency: "EUR", TaxJurisdiction: "DE", TaxabilityReason: "product_exempt"},
		{LineType: domain.LineTypeUsage, Description: "API calls (calls)", MeterUnit: "calls", Currency: "EUR", BillingPeriodStart: &start, BillingPeriodEnd: &issued},
	}
	inv := domain.Invoice{
		ID: "hc_inv_full", InvoiceNumber: "HC-202604-0008", Status: domain.InvoiceFinalized,
		PaymentStatus: domain.PaymentSucceeded, Currency: "EUR",
		SubtotalCents: 8800, DiscountCents: 500, TaxAmountCents: 1120, TaxName: "VAT", TaxRate: 19, TaxCountry: "DE",
		TaxExemptReason: "Nonprofit certificate 123", TotalAmountCents: 9420,
		CreditsAppliedCents: 700, AmountPaidCents: 7720, AmountDueCents: 0,
		Memo:     "Thank you for your business.",
		IssuedAt: &issued, DueAt: &due, PaidAt: &paid, NetPaymentTermDays: 30,
		BillingPeriodStart: start, BillingPeriodEnd: issued, BillingPeriodDisplay: "Mar 1 – Mar 31, 2026",
	}
	bt := BillToInfo{Name: "Acme GmbH", Email: "billing@acme.example", AddressLine1: "Hauptstrasse 1", City: "Berlin", PostalCode: "10115", Country: "DE", TaxID: "DE987654321"}
	cns := []CreditNoteInfo{
		{Number: "CN-0001", Reason: "Duplicate line", Amount: 1000},
		{Number: "CN-0002", Reason: "Outage credit", Amount: 2000, CreditAmountCents: 2000, TaxAmountCents: 320},
	}
	company := CompanyInfo{
		Name: "Seller Ltd", Email: "billing@seller.example", AddressLine1: "1 High Street", City: "Dublin", PostalCode: "D02", Country: "IE",
		BrandColor: "#1a73e8", TaxID: "IE1234567T", TaxIDType: "eu_vat",
		SupportURL: "https://help.seller.example", Footer: "Bank transfer: IE29 AIBK 9311 5212 3456 78",
	}
	return inv, items, bt, cns, company
}
