package invoice

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/testutil/pdftest"
)

// TestRenderPDF_WholeFilePinned pins the invoice PDF byte for byte on three
// cases: one page with every optional block, a draft whose line table runs
// over pages, and a voided invoice over pages. Each file's sha256 is pinned,
// with the footer's time fixed (fileTimeKey): a render is otherwise the same
// file in every process. So the pins hold every line, fill, color and
// position, not only the text.
//
// The credit note has the same three pins. Moving code the two renderers
// share must move neither; a moved hash is a difference between them that the
// move lost. Re-capture a hash only in a change meant to alter the document,
// and say why in its PR.
func TestRenderPDF_WholeFilePinned(t *testing.T) {
	made := time.Date(2026, 4, 2, 9, 30, 0, 0, time.UTC)
	cases := []struct {
		name  string
		pages int // the page count the case must have, so it pins what it says
		mark  string
		want  string
		build func() (domain.Invoice, []domain.InvoiceLineItem, BillToInfo, []CreditNoteInfo, CompanyInfo)
	}{
		{name: "one page, every block", pages: 1, want: "27c1bcff540ed81954ea0f92b19ecb85c0df740ea146b0cd9d4a07b251300bf7", build: fullInvoice},
		{name: "draft over pages", pages: 2, mark: "DRAFT", want: "06db4451c2f81899ac9afa6e306b0a195cfb481cd7ecb54f5a145c6e70f2b829", build: func() (domain.Invoice, []domain.InvoiceLineItem, BillToInfo, []CreditNoteInfo, CompanyInfo) {
			inv, items := longInvoice(60, domain.InvoiceDraft)
			for i := 0; i < len(items); i += 7 {
				items[i].Description = fmt.Sprintf("Usage line %02d: a description long enough to wrap onto a second line inside its column", i+1)
			}
			return inv, items, BillToInfo{Name: "Acme Corp"}, nil, CompanyInfo{Name: "Seller Ltd"}
		}},
		{name: "voided over pages", pages: 2, mark: "VOID", want: "557bfd823e321d4a2c0abb46874c55609366140b3462ce4cade8d42d939e07ca", build: func() (domain.Invoice, []domain.InvoiceLineItem, BillToInfo, []CreditNoteInfo, CompanyInfo) {
			inv, items := longInvoice(60, domain.InvoiceVoided)
			return inv, items, BillToInfo{Name: "Acme Corp"}, nil, CompanyInfo{Name: "Seller Ltd"}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			inv, items, bt, cns, company := c.build()
			ctx := context.WithValue(clock.WithEffectiveNow(context.Background(), made), fileTimeKey{}, made)
			render := func() []byte {
				out, err := RenderPDF(ctx, inv, items, bt, cns, company)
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
				t.Errorf("PDF sha256 = %s, want %s (the document changed)", got, c.want)
			}
		})
	}
}

// fullInvoice is a one-page finalized invoice with every optional block: a
// brand color, the seller's tax ID, a bill-to address and tax ID, every
// quantity shape, a discount, credits applied, a credit note, a
// reverse-charge legend, a memo, the footer text and a support link.
func fullInvoice() (domain.Invoice, []domain.InvoiceLineItem, BillToInfo, []CreditNoteInfo, CompanyInfo) {
	issued := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	due := issued.AddDate(0, 0, 30)
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	nominal := decimal.RequireFromString("0.0003")
	items := []domain.InvoiceLineItem{
		{LineType: domain.LineTypeUsage, Description: "GPU hours", Quantity: 1, QuantityDecimal: decimal.RequireFromString("1.5"), UnitAmountCents: 667, AmountCents: 1000, TotalAmountCents: 1000, Currency: "EUR", TaxJurisdiction: "DE", BillingPeriodStart: &start, BillingPeriodEnd: &issued},
		{LineType: domain.LineTypeUsage, Description: "Tokens (tokens)", MeterUnit: "tokens", Quantity: 6000000, QuantityDecimal: decimal.NewFromInt(6000000), AmountCents: 1800, TotalAmountCents: 1800, Currency: "EUR", TaxJurisdiction: "FR", NominalUnitAmountDecimal: &nominal, BillingPeriodStart: &start, BillingPeriodEnd: &issued},
		{LineType: domain.LineTypeBaseFee, Description: "Pro plan", Quantity: 3, UnitAmountCents: 1000, AmountCents: 3000, TotalAmountCents: 3000, Currency: "EUR", TaxJurisdiction: "DE", BillingPeriodStart: &start, BillingPeriodEnd: &issued},
		{LineType: domain.LineTypeAddOn, Description: "Onboarding credits", Quantity: 1500, UnitAmountCents: 2, AmountCents: 3000, TotalAmountCents: 3000, Currency: "EUR"},
	}
	inv := domain.Invoice{
		ID: "hc_inv_full", InvoiceNumber: "HC-202604-0008", Status: domain.InvoiceFinalized,
		PaymentStatus: domain.PaymentPending, Currency: "EUR",
		SubtotalCents: 8800, DiscountCents: 500, CreditsAppliedCents: 700,
		TotalAmountCents: 8300, AmountDueCents: 7600,
		TaxName: "VAT", TaxReverseCharge: true, TaxCountry: "DE",
		Memo:     "Thank you for your business.",
		IssuedAt: &issued, DueAt: &due, NetPaymentTermDays: 30,
		BillingPeriodStart: start, BillingPeriodEnd: issued,
	}
	bt := BillToInfo{Name: "Acme GmbH", Email: "billing@acme.example", AddressLine1: "Hauptstrasse 1", City: "Berlin", PostalCode: "10115", Country: "DE", TaxID: "DE987654321"}
	cns := []CreditNoteInfo{{Number: "CN-0001", Reason: "Outage credit", Amount: 1000, CreditAmountCents: 1000}}
	company := CompanyInfo{
		Name: "Seller Ltd", Email: "billing@seller.example", AddressLine1: "1 High Street", City: "Dublin", PostalCode: "D02", Country: "IE",
		BrandColor: "#1a73e8", TaxID: "IE1234567T", TaxIDType: "eu_vat",
		SupportURL: "https://help.seller.example", Footer: "Bank transfer: IE29 AIBK 9311 5212 3456 78",
	}
	return inv, items, bt, cns, company
}
