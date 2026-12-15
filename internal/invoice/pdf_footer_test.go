package invoice

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/pdfdoc"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/testutil/pdftest"
)

// The invoice footer and the support URL are settings the dashboard says
// print on invoices. Neither did: nothing read the footer, and the support
// URL reached emails only (sweep 2026-10-21, C1 and C6). These tests render
// through BuildPDFContext, the one builder every invoice PDF (email,
// download, hosted) uses, and read the PDF back.

// renderedText renders inv through BuildPDFContext with ts as the live
// settings and returns every page.
func renderedText(t *testing.T, inv domain.Invoice, items []domain.InvoiceLineItem, ts domain.TenantSettings) []pdftest.Page {
	t.Helper()
	customers := &fakePDFCustomers{cust: domain.Customer{DisplayName: "Acme Corp"}}
	bt, ci, cns, err := BuildPDFContext(context.Background(), customers, &fakePDFSettings{ts: ts}, nil, "t1", inv)
	if err != nil {
		t.Fatalf("pdf context: %v", err)
	}
	out, err := RenderPDF(context.Background(), inv, items, bt, cns, ci)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	return pdftest.Read(t, out)
}

func onAnyPage(pages []pdftest.Page, s string) bool {
	for _, p := range pages {
		if p.Has(s) {
			return true
		}
	}
	return false
}

// An issued invoice prints the footer it was issued with (inv.Footer), not
// the setting as it is now: a footer carries payment details and legal text,
// which belong to the issued document (ADR-109). A draft is a preview and
// prints the current setting, so the operator sees what finalizing will
// issue. The support URL is branding and is always the current one.
func TestRenderPDF_FooterAndSupportURL(t *testing.T) {
	ts := domain.TenantSettings{
		CompanyName:   "Seller Ltd",
		InvoiceFooter: "Pay by bank transfer.\nIBAN DE00 1234 5678 9000",
		SupportURL:    "https://seller.test/help",
	}
	const support = "Need help? https://seller.test/help"

	t.Run("draft prints the current footer", func(t *testing.T) {
		inv, items := longInvoice(2, domain.InvoiceDraft)
		pages := renderedText(t, inv, items, ts)
		for _, s := range []string{"Pay by bank transfer.", "IBAN DE00 1234 5678 9000", support} {
			if !onAnyPage(pages, s) {
				t.Errorf("draft PDF does not print %q", s)
			}
		}
	})

	t.Run("issued prints the footer it was issued with", func(t *testing.T) {
		inv, items := longInvoice(2, domain.InvoiceFinalized)
		inv.Footer = "Old bank: IBAN GB00 0000"
		pages := renderedText(t, inv, items, ts)
		if !onAnyPage(pages, "Old bank: IBAN GB00 0000") {
			t.Error("issued PDF does not print the invoice's own footer")
		}
		if onAnyPage(pages, "Pay by bank transfer.") {
			t.Error("issued PDF prints the current setting; a later edit must not change an issued invoice")
		}
		if !onAnyPage(pages, support) {
			t.Errorf("issued PDF does not print %q", support)
		}
	})

	t.Run("issued before footers were copied prints none", func(t *testing.T) {
		inv, items := longInvoice(2, domain.InvoicePaid)
		pages := renderedText(t, inv, items, ts)
		if onAnyPage(pages, "Pay by bank transfer.") {
			t.Error("an invoice issued with no footer gained the current one")
		}
	})

	t.Run("nothing set prints nothing", func(t *testing.T) {
		inv, items := longInvoice(2, domain.InvoiceDraft)
		pages := renderedText(t, inv, items, domain.TenantSettings{CompanyName: "Seller Ltd"})
		for _, p := range pages {
			for _, r := range p.Runs {
				if strings.HasPrefix(r.Text, "Need help?") {
					t.Errorf("support line %q printed with no support URL set", r.Text)
				}
			}
		}
	})
}

// A footer may be 1,000 characters across several lines. It wraps inside
// the page and moves to the next page with the rest of the closing block,
// at every invoice length that pushes that block toward a page break.
func TestRenderPDF_LongFooterStaysOnThePage(t *testing.T) {
	var words []string
	for i := 1; len(strings.Join(words, " ")) < 980; i++ {
		words = append(words, fmt.Sprintf("ftr%03d", i))
	}
	footer := strings.Join(words[:len(words)/2], " ") + "\n" + strings.Join(words[len(words)/2:], " ")
	ts := domain.TenantSettings{InvoiceFooter: footer, SupportURL: "https://seller.test/help"}
	for n := 20; n <= 45; n++ {
		t.Run(fmt.Sprintf("lines=%d", n), func(t *testing.T) {
			inv, items := longInvoice(n, domain.InvoiceDraft)
			pages := renderedText(t, inv, items, ts)
			checkPages(t, pages, items, pdfdoc.FormatCents("$", inv.AmountDueCents))
			var printed []string
			for _, p := range pages {
				for _, r := range p.Runs {
					if strings.Contains(r.Text, "ftr") {
						printed = append(printed, strings.Fields(r.Text)...)
					}
				}
			}
			if got := strings.Join(printed, " "); got != strings.Join(words, " ") {
				t.Errorf("footer printed as %q, want every word once, in order", got)
			}
			if !onAnyPage(pages, "Need help? https://seller.test/help") {
				t.Error("support line missing")
			}
		})
	}
}

// A footer of many short lines (bank details, one per line) can be taller
// than what is left of the page, or than a whole page, while still under the
// 1000-character limit. It breaks across pages like any other long block:
// every line prints once, in order, on the page, and nothing is drawn past
// the bottom edge or over the page number.
func TestRenderPDF_ManyFooterLinesStayOnThePage(t *testing.T) {
	var lines []string
	for i := 1; i <= 70; i++ {
		lines = append(lines, fmt.Sprintf("Bank line %02d", i))
	}
	ts := domain.TenantSettings{InvoiceFooter: strings.Join(lines, "\n"), SupportURL: "https://seller.test/help"}
	for _, n := range []int{2, 20, 40} {
		t.Run(fmt.Sprintf("items=%d", n), func(t *testing.T) {
			inv, items := longInvoice(n, domain.InvoiceDraft)
			pages := renderedText(t, inv, items, ts)
			for _, m := range pdftest.Misplaced(pages, edgeGap, bodyFloor, isPageNumber) {
				t.Error(m)
			}
			for _, m := range pdftest.Overlapping(pages, textGap, isWatermark) {
				t.Error(m)
			}
			var printed []string
			generated := false
			for _, p := range pages {
				for _, r := range p.Runs {
					if strings.HasPrefix(r.Text, "Bank line ") {
						printed = append(printed, r.Text)
					}
					generated = generated || strings.HasPrefix(r.Text, "Generated on ")
				}
			}
			if got, want := strings.Join(printed, "|"), strings.Join(lines, "|"); got != want {
				t.Errorf("footer printed as %q, want every line once, in order", got)
			}
			if !onAnyPage(pages, "Need help? https://seller.test/help") {
				t.Error("support line missing")
			}
			if !generated {
				t.Error("Generated on line missing")
			}
		})
	}
}

// The footer says when the file was made, in machine time, even when the
// work carries another instant: that instant dates the invoice, not the file.
func TestRenderPDF_GeneratedOnIsMachineTime(t *testing.T) {
	inv, items := longInvoice(2, domain.InvoiceFinalized)
	ctx := clock.WithEffectiveNow(context.Background(), time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	customers := &fakePDFCustomers{cust: domain.Customer{DisplayName: "Acme Corp"}}
	bt, ci, cns, err := BuildPDFContext(ctx, customers, &fakePDFSettings{}, nil, "t1", inv)
	if err != nil {
		t.Fatalf("pdf context: %v", err)
	}
	out, err := RenderPDF(ctx, inv, items, bt, cns, ci)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	want := "Generated on " + time.Now().UTC().Format("Jan 2, 2006")
	for _, p := range pdftest.Read(t, out) {
		for _, r := range p.Runs {
			if strings.HasPrefix(r.Text, "Generated on ") {
				if !strings.HasPrefix(r.Text, want) {
					t.Errorf("footer %q, want it to start %q", r.Text, want)
				}
				return
			}
		}
	}
	t.Error("Generated on line missing")
}
