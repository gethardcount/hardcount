package invoice

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/pdfdoc"
	"github.com/gethardcount/hardcount/internal/testutil/pdftest"
)

// A line description over 50 characters used to print as its first 47 and
// "..." (#1228), and the totals block was 140pt wide with its amounts
// right-aligned 75pt short of the Amount column, so a large amount or a
// long tax name ran into its label (#1178). These tests read the rendered
// PDF back. checkPages finds every description whole and checks no text
// is drawn over other text.

// longDesc is 120 characters, an AI usage line of the kind #1228 names.
const longDesc = "Claude Sonnet 4 output tokens, batch API, workspace research-eu-west1, project atlas-retrieval, April 1 to April 30 2026"

// TestRenderPDF_LongDescriptionWraps: a 120-character description and a
// 180-character one with no space print whole, wrapped inside their
// column, with the row's amount beside the first line. A short description
// stays on one line.
func TestRenderPDF_LongDescriptionWraps(t *testing.T) {
	if n := utf8.RuneCountInString(longDesc); n != 120 {
		t.Fatalf("longDesc is %d characters, want 120", n)
	}
	inv, items := longInvoice(3, domain.InvoiceFinalized)
	items[0].Description = longDesc
	items[1].Description = "ref " + strings.Repeat("0123456789", 18)
	// items[2] keeps "Usage line 03", short enough for one line.
	out, err := RenderPDF(context.Background(), inv, items, BillToInfo{Name: "Acme Corp"}, nil, CompanyInfo{Name: "Seller Ltd"})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	pages := pdftest.Read(t, out)
	checkPages(t, pages, items, pdfdoc.FormatCents("$", inv.AmountDueCents))

	rows := descriptionLines(t, pages, items)
	for i, wrapped := range []bool{true, true, false} {
		if got := len(rows[i]); wrapped != (got > 1) {
			t.Errorf("line %q takes %d lines; wrapped: %v, want %v", items[i].Description, got, got > 1, wrapped)
		}
		amount := pdfdoc.FormatCents("$", items[i].AmountCents)
		first := rows[i][0]
		beside := false
		for _, r := range pages[first.Page].Find(amount) {
			beside = beside || (r.Y == first.Y && r.X > descColEnd)
		}
		if !beside {
			t.Errorf("line %q: its amount %s is not beside its first line", items[i].Description, amount)
		}
	}
}

// wrappedInvoice is longInvoice with every description long enough to
// wrap onto three lines.
func wrappedInvoice(n int) (domain.Invoice, []domain.InvoiceLineItem) {
	inv, items := longInvoice(n, domain.InvoiceFinalized)
	for i := range items {
		items[i].Description = fmt.Sprintf("Row %02d: %s, %s", i+1, longDesc, "cache reads included")
	}
	return inv, items
}

// TestRenderPDF_PageBreaks_WrappedRows: rows of three lines each, from 1
// to 40 of them. A row grows with its wrapped description, and the page
// break uses that height, so a row never splits over two pages and the
// next row never prints over its last lines. Every count puts the break at
// a different line of a row.
func TestRenderPDF_PageBreaks_WrappedRows(t *testing.T) {
	for n := 1; n <= 40; n++ {
		t.Run(fmt.Sprintf("rows=%d", n), func(t *testing.T) {
			inv, items := wrappedInvoice(n)
			out, err := RenderPDF(context.Background(), inv, items, BillToInfo{Name: "Acme Corp"}, nil, CompanyInfo{Name: "Seller Ltd"})
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			pages := pdftest.Read(t, out)
			checkPages(t, pages, items, pdfdoc.FormatCents("$", inv.AmountDueCents))
			for i, lines := range descriptionLines(t, pages, items) {
				if len(lines) < 3 {
					t.Fatalf("row %d takes %d lines, want 3 or more", i+1, len(lines))
				}
			}
			if n == 40 && len(pages) < 3 {
				t.Errorf("40 rows of 3 lines: %d pages, want 3 or more", len(pages))
			}
		})
	}
}

// words is n short words, about 9 to a wrapped line.
func words(n int) string {
	w := make([]string, n)
	for i := range w {
		w[i] = fmt.Sprintf("w%03d", i+1)
	}
	return strings.Join(w, " ")
}

// TestRenderPDF_PageBreaks_TallFirstRow: the table header stays with the
// first row, by the row's real height. A first row of about 47 to 58
// lines fits on a page, but past about 50 not in what page 1 has left
// under the details; header and row then open page 2 together, and no
// header is left alone on page 1.
func TestRenderPDF_PageBreaks_TallFirstRow(t *testing.T) {
	stayed, moved := false, false
	for n := 420; n <= 520; n += 10 {
		t.Run(fmt.Sprintf("words=%d", n), func(t *testing.T) {
			inv, items := longInvoice(2, domain.InvoiceFinalized)
			items[0].Description = words(n)
			out, err := RenderPDF(context.Background(), inv, items, BillToInfo{Name: "Acme Corp"}, nil, CompanyInfo{Name: "Seller Ltd"})
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			pages := pdftest.Read(t, out)
			checkPages(t, pages, items, pdfdoc.FormatCents("$", inv.AmountDueCents))
			first := descriptionLines(t, pages, items)[0]
			if len(first) > 58 {
				t.Fatalf("the first row takes %d lines, more than a page holds; this sweep is for rows that fit", len(first))
			}
			stayed = stayed || first[0].Page == 0
			moved = moved || first[0].Page == 1
		})
	}
	if !stayed || !moved {
		t.Errorf("first rows stayed on page 1: %v, moved to page 2: %v; the sweep must cross the break", stayed, moved)
	}
}

// TestRenderPDF_DescriptionTallerThanPage: a description has no length
// limit. One taller than a whole page starts where it is and carries on
// over the page break, under the repeated table header, and the rows
// after it follow.
func TestRenderPDF_DescriptionTallerThanPage(t *testing.T) {
	inv, items := longInvoice(3, domain.InvoiceFinalized)
	items[1].Description = words(900)
	out, err := RenderPDF(context.Background(), inv, items, BillToInfo{Name: "Acme Corp"}, nil, CompanyInfo{Name: "Seller Ltd"})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	pages := pdftest.Read(t, out)
	if len(pages) < 2 {
		t.Fatalf("%d page, want the description to run onto a second", len(pages))
	}
	for _, m := range pdftest.Misplaced(pages, edgeGap, bodyFloor, isPageNumber) {
		t.Error(m)
	}
	for _, m := range pdftest.Overlapping(pages, textGap, isWatermark) {
		t.Error(m)
	}
	rows := descriptionLines(t, pages, items)
	long := rows[1]
	if rows[0][0].Page != 0 || long[0].Page != 0 {
		t.Errorf("the rows start on pages %d and %d, want both on page 1", rows[0][0].Page+1, long[0].Page+1)
	}
	for j, l := range long {
		if l.X+l.W > descColEnd {
			t.Errorf("%q ends at x %.1f, past the description column (%.0f)", l.Text, l.X+l.W, descColEnd)
		}
		if j > 0 && l.Page == long[j-1].Page && l.Y >= long[j-1].Y {
			t.Errorf("%q (page %d, y %.1f) is not under the line before it", l.Text, l.Page+1, l.Y)
		}
		if j > 0 && l.Page != long[j-1].Page {
			hdr := pages[l.Page].Find("Description")
			if len(hdr) != 1 || hdr[0].Y <= l.Y {
				t.Errorf("page %d: no table header above the description's next line", l.Page+1)
			}
		}
	}
	end := long[len(long)-1]
	next := rows[2][0]
	if next.Page < end.Page || (next.Page == end.Page && next.Y >= end.Y) {
		t.Errorf("the row after the long one (page %d, y %.1f) is not after its last line (page %d, y %.1f)", next.Page+1, next.Y, end.Page+1, end.Y)
	}
	if last := pages[len(pages)-1]; !last.Has("Amount Due") {
		t.Error("Amount Due is not on the last page")
	}
}

// TestRenderPDF_TotalsDoNotOverlap fills every row of the totals block and
// checks no label runs into its amount. Small amounts are the control: they
// fit before and after #1178. Amounts of $10,000 and more, and a long tax
// name, used to overlap; with both at once the tax label wraps.
func TestRenderPDF_TotalsDoNotOverlap(t *testing.T) {
	for _, tc := range []struct {
		name    string
		scale   int64
		taxName string
	}{
		{"small amounts", 1, "Sales Tax"},
		{"amounts of $10,000 and more", 100000, "Sales Tax"},
		{"long tax name", 1, "Goods and Services Tax"},
		{"long tax name and large amounts", 100000, "Goods and Services Tax"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.scale
			inv, items := longInvoice(3, domain.InvoiceFinalized)
			for i := range items {
				items[i].UnitAmountCents *= s
				items[i].AmountCents *= s
				items[i].TaxAmountCents = 360 * s
				items[i].TaxJurisdiction = []string{"IN-MH", "IN-KA", "IN-TN"}[i]
				items[i].TaxRate = 18
			}
			inv.SubtotalCents = 6000 * s
			inv.DiscountCents = 500 * s
			inv.TaxAmountCents = 1080 * s
			inv.TaxName = tc.taxName
			inv.TaxRate = 18
			inv.TaxCountry = "IN"
			inv.TotalAmountCents = inv.SubtotalCents - inv.DiscountCents + inv.TaxAmountCents
			inv.CreditsAppliedCents = 700 * s
			inv.AmountPaidCents = 900 * s
			inv.AmountDueCents = inv.TotalAmountCents - 1000*s - inv.CreditsAppliedCents - inv.AmountPaidCents
			cns := []CreditNoteInfo{
				{Number: "CN-0001", Reason: "Duplicate line", Amount: 1000 * s},
				{Number: "CN-0002", Reason: "Outage credit", Amount: 2000 * s, CreditAmountCents: 2000 * s},
			}
			out, err := RenderPDF(context.Background(), inv, items, BillToInfo{Name: "Acme Corp"}, cns, CompanyInfo{Name: "Seller Ltd"})
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			pages := pdftest.Read(t, out)
			checkPages(t, pages, items, pdfdoc.FormatCents("$", inv.AmountDueCents))
			taxLabel := tc.taxName + " (18%) [IN]"
			pdftest.FindWrapped(t, pages, 340, []string{"Subtotal", "Discount", taxLabel, "Total", "CN-0001 - Duplicate line", "Prepaid credits", "Amount Paid", "Amount Due"}, isTableChrome)
		})
	}
}

// TestRenderPDF_MemoAndExemptReasonWrap: a memo and a tax-exempt reason
// longer than a line wrap to the page width, and no text ends past the
// right margin; each printed on one line and ran past it. A newline in
// either starts a new line, as in the invoice footer. Of a "\r\n", the
// "\r" stays at the end of its line, where it prints blank.
func TestRenderPDF_MemoAndExemptReasonWrap(t *testing.T) {
	const memo = "Paid by bank transfer to the account on file, quoting reference HC-202604-0042 on the payment."
	const reason = "Registered charity 1180042, exempt under section 501(c)(3); certificate on file since 2024."
	cases := []struct{ name, sep string }{{"one paragraph", " "}, {"newline", "\n"}, {"CRLF", "\r\n"}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			inv, items := longInvoice(3, domain.InvoiceFinalized)
			inv.Memo = memo + c.sep + memo
			inv.TaxExemptReason = reason + c.sep + reason
			out, err := RenderPDF(context.Background(), inv, items, BillToInfo{Name: "Acme Corp"}, nil, CompanyInfo{Name: "Seller Ltd"})
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			// The right margin, where the amounts end. Not p.Width - Margin:
			// the file's page box rounds A4's 595.28pt width to 595.
			const rightMargin = 595.28 - pdfdoc.Margin
			pages := pdftest.Read(t, out)
			for pi, p := range pages {
				for _, r := range p.Runs {
					if end := r.X + r.W; end > rightMargin+0.01 {
						t.Errorf("page %d: %q ends at %.1f, past the right margin at %.2f", pi+1, r.Text, end, rightMargin)
					}
				}
			}
			for _, m := range pdftest.Overlapping(pages, textGap, isWatermark) {
				t.Error(m)
			}
			// The reason (in the tax legend) prints above the memo (in the
			// footer). Each part between newlines starts its own line at
			// the margin.
			texts := append(strings.Split("Tax-exempt: "+inv.TaxExemptReason, "\n"), strings.Split(inv.Memo, "\n")...)
			pdftest.FindWrapped(t, pages, pdfdoc.Margin, texts, func(pdftest.Run) bool { return false })
		})
	}
}

// TestRenderPDF_MemoAndExemptReasonTallerThanPage: a memo and a reason of
// 80 lines each break across pages between their lines. Every line prints
// once, in order, in its own size (a page break draws "(continued)" at
// 8pt), and nothing is drawn past the bottom or over the page number.
func TestRenderPDF_MemoAndExemptReasonTallerThanPage(t *testing.T) {
	var memo, reason []string
	for i := 1; i <= 80; i++ {
		memo = append(memo, fmt.Sprintf("Memo line %02d", i))
		reason = append(reason, fmt.Sprintf("Reason line %02d", i))
	}
	inv, items := longInvoice(3, domain.InvoiceFinalized)
	inv.Memo = strings.Join(memo, "\n")
	inv.TaxExemptReason = strings.Join(reason, "\n")
	out, err := RenderPDF(context.Background(), inv, items, BillToInfo{Name: "Acme Corp"}, nil, CompanyInfo{Name: "Seller Ltd"})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	pages := pdftest.Read(t, out)
	for _, m := range pdftest.Misplaced(pages, edgeGap, bodyFloor, isPageNumber) {
		t.Error(m)
	}
	for _, m := range pdftest.Overlapping(pages, textGap, isWatermark) {
		t.Error(m)
	}
	var got []string
	for _, p := range pages {
		for _, r := range p.Runs {
			size := 0.0
			switch {
			case strings.Contains(r.Text, "Reason line"):
				size = 8
			case strings.HasPrefix(r.Text, "Memo line"):
				size = 9
			default:
				continue
			}
			got = append(got, r.Text)
			if r.Size != size {
				t.Errorf("%q drawn at %gpt, want %gpt", r.Text, r.Size, size)
			}
		}
	}
	want := append([]string{"Tax-exempt: " + reason[0]}, reason[1:]...)
	if g, w := strings.Join(got, "|"), strings.Join(append(want, memo...), "|"); g != w {
		t.Errorf("printed %q, want every line once, in order: %q", g, w)
	}
}
