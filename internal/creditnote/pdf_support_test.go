package creditnote

import (
	"context"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/testutil/pdftest"
)

type cnStaticSettings struct{ ts domain.TenantSettings }

func (s cnStaticSettings) Get(context.Context, string) (domain.TenantSettings, error) {
	return s.ts, nil
}

// The dashboard says the support URL is printed for customers. The credit-note
// PDF did not print it (sweep 2026-10-21, C6). It is branding, so it is the
// current setting even on an issued credit note whose seller block is the
// copy taken at issue (ADR-109).
func TestCreditNotePDF_PrintsSupportURL(t *testing.T) {
	settings := cnStaticSettings{ts: domain.TenantSettings{
		CompanyName: "Seller Now Ltd",
		SupportURL:  "https://seller.test/help",
	}}
	h := NewHandler(nil, HandlerDeps{
		Customers: cnStaticCustomers{cust: domain.Customer{DisplayName: "Acme Corp"}},
		Settings:  settings,
		Invoices:  cnStaticInvoices{inv: domain.Invoice{InvoiceNumber: "HC-202604-0042", Currency: "USD"}},
	})

	for _, c := range []struct {
		name     string
		snapshot *domain.DocumentSupplier
	}{
		{"issued, seller copied at issue", &domain.DocumentSupplier{Name: "Seller At Issue Ltd"}},
		{"no copy (draft or issued before copies)", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			cn, items := longCreditNote(2, domain.CreditNoteIssued)
			cn.SupplierSnapshot = c.snapshot
			bt, ci, orig, err := h.assemblePDFContext(context.Background(), "t1", cn)
			if err != nil {
				t.Fatalf("assemble: %v", err)
			}
			out, err := RenderPDF(context.Background(), cn, items, orig, bt, ci)
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			found := false
			for _, p := range pdftest.Read(t, out) {
				found = found || p.Has("Need help? https://seller.test/help")
			}
			if !found {
				t.Error("credit-note PDF does not print the support URL")
			}
		})
	}
}

// A credit note states its invoice's reverse charge in the invoice's words,
// decided from the invoice's parties and lines, not the note's own: here the
// note's seller copy is Irish, and the invoice is Indian.
func TestCreditNotePDF_ReverseChargeInItsInvoicesWords(t *testing.T) {
	const gst = "Tax payable on reverse charge basis: YES — recipient is liable to pay GST under section 9(3)/9(4) of the CGST Act."
	rc := domain.Invoice{InvoiceNumber: "HC-202604-0099", Currency: "INR", TaxFacts: domain.TaxFacts{TaxReverseCharge: true}}
	indianSeller := rc
	indianSeller.SupplierSnapshot = &domain.DocumentSupplier{Name: "Seller India Pvt Ltd", Country: "IN"}
	for _, c := range []struct {
		name     string
		invoices cnStaticInvoices
	}{
		{"the invoice's seller is in India", cnStaticInvoices{inv: indianSeller}},
		{"a line of the invoice was taxed in India", cnStaticInvoices{inv: rc, lines: []domain.InvoiceLineItem{{TaxJurisdiction: "IN-MH"}}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := NewHandler(nil, HandlerDeps{
				Customers: cnStaticCustomers{cust: domain.Customer{DisplayName: "Acme Corp"}},
				Settings:  cnStaticSettings{ts: domain.TenantSettings{CompanyName: "Seller Ltd", CompanyCountry: "IE"}},
				Invoices:  c.invoices,
			})
			cn, items := longCreditNote(2, domain.CreditNoteIssued)
			cn.SupplierSnapshot = &domain.DocumentSupplier{Name: "Seller Ltd", Country: "IE"}
			bt, ci, orig, err := h.assemblePDFContext(context.Background(), "t1", cn)
			if err != nil {
				t.Fatalf("assemble: %v", err)
			}
			out, err := RenderPDF(context.Background(), cn, items, orig, bt, ci)
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			found := false
			for _, p := range pdftest.Read(t, out) {
				found = found || p.Has(gst)
			}
			if !found {
				t.Errorf("credit note does not print its invoice's GST sentence %q", gst)
			}
		})
	}
}
