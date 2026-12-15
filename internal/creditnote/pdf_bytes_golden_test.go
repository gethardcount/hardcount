package creditnote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/pdfdoc"
	"github.com/gethardcount/hardcount/internal/testutil/pdftest"
)

// TestRenderPDF_WholeFileUnchanged checks each case's whole PDF against a
// recorded sha256, so a change to any line, fill, color or position fails, not
// only a change to the text. It renders inside synctest.Test, whose clock
// reads 2000-01-01 00:00 UTC, so the footer's "Generated on" time is fixed;
// nothing else varies between runs.
//
// The invoice's test of the same name has the same three cases. Moving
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
		build func() (domain.CreditNote, []domain.CreditNoteLineItem, OriginalInvoiceInfo, BillToInfo, CompanyInfo)
	}{
		{name: "one page", pages: 1, want: "dea2cf7017b246657b31478e5ac51dd68f82ffcc4dca0c3d7accc2523c399577", build: fullCreditNote},
		{name: "long reason over pages", pages: 3, want: "1fae27039bd8f8450b6695f44fc2e225112f1fdd71ac11321c6ac60e667e568b", build: func() (domain.CreditNote, []domain.CreditNoteLineItem, OriginalInvoiceInfo, BillToInfo, CompanyInfo) {
			cn, items := longCreditNote(30, domain.CreditNoteIssued)
			var words []string
			for i := 1; i <= 900; i++ {
				words = append(words, fmt.Sprintf("w%03d", i))
			}
			cn.Reason = strings.Join(words, " ")
			return cn, items, longOrig, BillToInfo{Name: "Acme Corp"}, CompanyInfo{Name: "Seller Ltd"}
		}},
		{name: "voided over pages", pages: 2, mark: "VOID", want: "f311a5f459278b5cda9452e8d81f508becb897dd1e9d604d100e76b35661f461", build: func() (domain.CreditNote, []domain.CreditNoteLineItem, OriginalInvoiceInfo, BillToInfo, CompanyInfo) {
			// Reverse charge with no tax: the zero tax row.
			cn, items := longCreditNote(60, domain.CreditNoteVoided)
			voided := time.Date(2026, 4, 20, 0, 0, 0, 0, time.UTC)
			cn.VoidedAt = &voided
			cn.SubtotalCents, cn.TaxAmountCents = cn.TotalCents, 0
			orig := longOrig
			orig.ReverseCharge = vatReverseCharge
			return cn, items, orig, BillToInfo{Name: "Acme Corp"}, CompanyInfo{Name: "Seller Ltd"}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cn, items, orig, bt, company := c.build()
				render := func() []byte {
					out, err := RenderPDF(context.Background(), cn, items, orig, bt, company)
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
					t.Errorf("PDF sha256 = %s, want %s: the file changed; if meant, see the test's doc comment", got, c.want)
				}
			})
		})
	}
}

// vatReverseCharge is the reverse-charge sentence of an EU invoice.
var vatReverseCharge = pdfdoc.ReverseChargeSentence(domain.Invoice{TaxFacts: domain.TaxFacts{TaxReverseCharge: true}}, "IE", "DE", nil)

// fullCreditNote is a one-page issued credit note with these blocks on: the
// seller's and the buyer's addresses and tax IDs, the original invoice's
// number and date, a reason, its tax, a reverse-charge and an exempt legend,
// all three ways the money went back (to the card, to the credit balance,
// outside the system) and a support link.
func fullCreditNote() (domain.CreditNote, []domain.CreditNoteLineItem, OriginalInvoiceInfo, BillToInfo, CompanyInfo) {
	cn, items := longCreditNote(3, domain.CreditNoteIssued)
	cn.RefundAmountCents = 4000
	cn.CreditAmountCents = 2000
	cn.OutOfBandAmountCents = cn.TotalCents - 6000
	issued := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	orig := longOrig
	orig.IssuedAt = &issued
	orig.ReverseCharge = vatReverseCharge
	bt := BillToInfo{Name: "Acme GmbH", Email: "billing@acme.example", AddressLine1: "Hauptstrasse 1", City: "Berlin", PostalCode: "10115", Country: "DE", TaxID: "DE987654321"}
	company := CompanyInfo{
		Name: "Seller Ltd", Email: "billing@seller.example", Phone: "+353 1 555 0100", AddressLine1: "1 High Street", City: "Dublin", PostalCode: "D02", Country: "IE",
		TaxID: "IE1234567T", SupportURL: "https://help.seller.example",
	}
	return cn, items, orig, bt, company
}
