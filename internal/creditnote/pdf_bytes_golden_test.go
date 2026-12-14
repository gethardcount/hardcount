package creditnote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/testutil/pdftest"
)

// TestRenderPDF_WholeFilePinned pins the credit note PDF byte for byte on
// three cases: one page with every optional block, a note whose reason and
// line table run over pages, and a voided note over pages. Each file's sha256
// is pinned, with the footer's time fixed (fileTimeKey): a render is otherwise
// the same file in every process. So the pins hold every line, fill, color
// and position, not only the text.
//
// The invoice has the same three pins. Moving code the two renderers share
// must move neither; a moved hash is a difference between them that the move
// lost. Re-capture a hash only in a change meant to alter the document, and
// say why in its PR.
func TestRenderPDF_WholeFilePinned(t *testing.T) {
	made := time.Date(2026, 4, 16, 9, 30, 0, 0, time.UTC)
	cases := []struct {
		name  string
		pages int // the page count the case must have, so it pins what it says
		mark  string
		want  string
		build func() (domain.CreditNote, []domain.CreditNoteLineItem, OriginalInvoiceInfo, BillToInfo, CompanyInfo)
	}{
		{name: "one page, every block", pages: 1, want: "f3c35d649a6148aa31360f052a71c7613abde3627450d3d623ff525dc7cf59b7", build: fullCreditNote},
		{name: "long reason over pages", pages: 2, want: "7d298144be3610bb40ab61c8b71aecc897c69079d2ba7b25644d7920bc8afb17", build: func() (domain.CreditNote, []domain.CreditNoteLineItem, OriginalInvoiceInfo, BillToInfo, CompanyInfo) {
			cn, items := longCreditNote(30, domain.CreditNoteIssued)
			var words []string
			for i := 1; i <= 150; i++ {
				words = append(words, fmt.Sprintf("word%03d", i))
			}
			cn.Reason = strings.Join(words, " ")
			return cn, items, longOrig, BillToInfo{Name: "Acme Corp"}, CompanyInfo{Name: "Seller Ltd"}
		}},
		{name: "voided over pages", pages: 2, mark: "VOID", want: "72b8c4d88222afe4250d2f8523f490cece2d914a9c9386269dfedd30e22e2c37", build: func() (domain.CreditNote, []domain.CreditNoteLineItem, OriginalInvoiceInfo, BillToInfo, CompanyInfo) {
			cn, items := longCreditNote(60, domain.CreditNoteVoided)
			return cn, items, longOrig, BillToInfo{Name: "Acme Corp"}, CompanyInfo{Name: "Seller Ltd"}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cn, items, orig, bt, company := c.build()
			ctx := context.WithValue(clock.WithEffectiveNow(context.Background(), made), fileTimeKey{}, made)
			render := func() []byte {
				out, err := RenderPDF(ctx, cn, items, orig, bt, company)
				if err != nil {
					t.Fatalf("render: %v", err)
				}
				return out
			}
			out := render()
			if string(render()) != string(out) {
				t.Fatal("two renders of one credit note differ")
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

// fullCreditNote is a one-page issued credit note with every optional
// block: the seller's and the buyer's addresses and tax IDs, a reason, its
// tax, a reverse-charge and an exempt legend, a refund to the card and the
// rest returned another way, and a support link.
func fullCreditNote() (domain.CreditNote, []domain.CreditNoteLineItem, OriginalInvoiceInfo, BillToInfo, CompanyInfo) {
	cn, items := longCreditNote(3, domain.CreditNoteIssued)
	cn.RefundAmountCents = 4000
	cn.OutOfBandAmountCents = cn.TotalCents - 4000
	issued := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	orig := longOrig
	orig.IssuedAt = &issued
	orig.ReverseCharge = true
	bt := BillToInfo{Name: "Acme GmbH", Email: "billing@acme.example", AddressLine1: "Hauptstrasse 1", City: "Berlin", PostalCode: "10115", Country: "DE", TaxID: "DE987654321"}
	company := CompanyInfo{
		Name: "Seller Ltd", Email: "billing@seller.example", Phone: "+353 1 555 0100", AddressLine1: "1 High Street", City: "Dublin", PostalCode: "D02", Country: "IE",
		TaxID: "IE1234567T", SupportURL: "https://help.seller.example",
	}
	return cn, items, orig, bt, company
}
