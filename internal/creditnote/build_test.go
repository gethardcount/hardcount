package creditnote

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// A create with lines and no refund made in Stripe is refused before it
// reads anything: no credit note lowers an invoice or adds credit now. The
// message names what to do instead, and nothing is stored.
func TestCreate_RefusesANoteWithoutARefund(t *testing.T) {
	inv := cardInvoice()
	store := newMemStore()
	svc := NewService(store, &memInvoiceReader{invoices: map[string]domain.Invoice{inv.ID: inv}}, nil)
	svc.SetNumberGenerator(&fakeCNNumbers{})
	lines := []CreditLineInput{{Description: "adjustment", Quantity: 1, UnitAmountCents: 1000}}

	for name, id := range map[string]string{"no stripe_refund_id": "", "a blank one": "  "} {
		_, err := svc.Create(context.Background(), "t1", CreateInput{
			InvoiceID: inv.ID, Reason: "billing error", StripeRefundID: id, Lines: lines,
		})
		if !errors.Is(err, errs.ErrValidation) || errs.Field(err) != "stripe_refund_id" {
			t.Fatalf("%s: err = %v, want 422 on stripe_refund_id", name, err)
		}
		for _, want := range []string{"POST /v1/invoices/{id}/unused-credit/refund", "POST /v1/credits/grant", "void it", "refund it in Stripe", "other than a top-up, record the refund in your own books"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: message %q does not name %q", name, err.Error(), want)
			}
		}
	}
	if _, err := svc.Create(context.Background(), "t1", CreateInput{Reason: "billing error", Lines: lines}); errs.Field(err) != "invoice_id" {
		t.Errorf("no invoice_id: err = %v, want it required", err)
	}
	if len(store.notes) != 0 {
		t.Errorf("%d credit notes stored, want none", len(store.notes))
	}
}

// A note needs a line, and each line a quantity and an amount.
func TestCheckLines(t *testing.T) {
	for name, lines := range map[string][]CreditLineInput{
		"no line":     nil,
		"no quantity": {{Description: "x", Quantity: 0, UnitAmountCents: 100}},
		"no amount":   {{Description: "x", Quantity: 1, UnitAmountCents: 0}},
	} {
		if err := checkLines(lines); errs.Field(err) != "lines" {
			t.Errorf("%s: err = %v, want a validation error on lines", name, err)
		}
	}
	if err := checkLines([]CreditLineInput{{Description: "x", Quantity: 2, UnitAmountCents: 100}}); err != nil {
		t.Errorf("a valid line: %v", err)
	}
}

// noteLines sums the lines without wrapping: an absurd line (3e9 × 4e9
// cents) once wrapped int64 to a negative total that passed the cap. A line
// may name the invoice line it credits; the column has no foreign key, so an
// id that is not a line of this invoice, another account's included, is
// refused rather than stored as given.
func TestNoteLines(t *testing.T) {
	own := func() ([]domain.InvoiceLineItem, error) { return []domain.InvoiceLineItem{{ID: "ili_own"}}, nil }
	for name, lines := range map[string][]CreditLineInput{
		"one line wraps": {{Description: "typo", Quantity: 3_000_000_000, UnitAmountCents: 4_000_000_000}},
		"two lines wrap when added": {
			{Description: "a", Quantity: 1, UnitAmountCents: math.MaxInt64 - 10},
			{Description: "b", Quantity: 1, UnitAmountCents: 100},
		},
	} {
		if _, _, err := noteLines(CreateInput{Lines: lines}, own); err == nil || !strings.Contains(err.Error(), "too large") {
			t.Errorf("%s: err = %v, want the line refused as too large", name, err)
		}
	}

	line := func(id string) CreateInput {
		return CreateInput{Lines: []CreditLineInput{{InvoiceLineItemID: id, Description: "adj", Quantity: 2, UnitAmountCents: 500}}}
	}
	if _, _, err := noteLines(line("ili_someone_elses"), own); errs.Field(err) != "lines[0].invoice_line_item_id" {
		t.Errorf("a line id not on this invoice: err = %v, want it refused", err)
	}
	for _, id := range []string{"ili_own", ""} {
		rows, total, err := noteLines(line(id), own)
		if err != nil || total != 1000 || len(rows) != 1 || rows[0].AmountCents != 1000 || rows[0].InvoiceLineItemID != id {
			t.Errorf("line id %q: rows %+v, total %d, err %v; want one line of 1000", id, rows, total, err)
		}
	}
}

// A note may not credit more than the invoice's notes leave, and the check
// cannot wrap: a note of MaxInt64-1 cents on a 100.00 invoice is refused.
func TestFitsCreditable(t *testing.T) {
	inv := domain.Invoice{TotalAmountCents: 10000, Currency: "USD"}
	if err := fitsCreditable(inv, math.MaxInt64-1, 0); errs.Field(err) != "lines" {
		t.Errorf("a huge note: err = %v, want refused on lines", err)
	}
	if err := fitsCreditable(inv, 4001, 6000); errs.Field(err) != "lines" || !strings.Contains(err.Error(), "40.00") {
		t.Errorf("one cent over what is left: err = %v, want refused naming the 40.00 left", err)
	}
	if err := fitsCreditable(inv, 4000, 6000); err != nil {
		t.Errorf("exactly what is left: %v", err)
	}
	if err := fitsCreditable(inv, 1, 10000); !errors.Is(err, errs.ErrInvalidState) {
		t.Errorf("a fully credited invoice: err = %v, want invalid state", err)
	}
}

// A note that records a refund made in Stripe sends that refund's amount to
// the card and the rest of its total out of band. The two must add up to the
// total, each 0 or more, summed without wrapping, and the card part must fit
// what the card has left: what it paid, less the card refunds of notes and
// the refunds made in Stripe that no note holds (the over-refund cap).
func TestBuildCreditNote_SplitsTheTotalAndCapsTheCard(t *testing.T) {
	inv := cardInvoice()
	inv.TotalAmountCents, inv.AmountPaidCents = 10000, 10000
	room := cardRoom{CardRefunds: CardRefunds{NotesCents: 5000, StripeCents: 1000}, refundable: 4000}
	for _, tc := range []struct {
		name            string
		refund, oob     int64
		field           string // "" = built
		messageContains string
	}{
		{name: "card and out of band add up", refund: 3000, oob: 2000},
		{name: "the whole card room", refund: 4000, oob: 1000},
		{name: "short of the total", refund: 3000, oob: 1000, field: "allocation"},
		{name: "a negative part", refund: 6000, oob: -1000, field: "allocation"},
		{name: "a sum past int64", refund: 1002, oob: math.MaxInt64, field: "allocation"},
		{name: "one cent over the card room", refund: 4001, oob: 999, field: "refund_amount_cents",
			messageContains: "$50.00 already refunded by credit notes, $10.00 by refunds made in Stripe that no credit note holds. Reduce refund_amount_cents and route the rest to out_of_band_amount_cents."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cn, err := buildCreditNote(CreateInput{InvoiceID: inv.ID, Reason: " refund ", RefundAmountCents: tc.refund, OutOfBandAmountCents: tc.oob},
				inv, 5000, noteTax{net: 5000}, room)
			if tc.field != "" {
				if errs.Field(err) != tc.field || !strings.Contains(err.Error(), tc.messageContains) {
					t.Fatalf("err = %v, want refused on %s naming %q", err, tc.field, tc.messageContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("buildCreditNote: %v", err)
			}
			if cn.RefundAmountCents != tc.refund || cn.OutOfBandAmountCents != tc.oob || cn.CreditAmountCents != 0 ||
				cn.TotalCents != 5000 || cn.Reason != "refund" || cn.Status != domain.CreditNoteDraft || cn.CustomerID != inv.CustomerID {
				t.Errorf("built %+v, want card %d, out of band %d, no credit, of 5000", cn, tc.refund, tc.oob)
			}
		})
	}
}

// A note that does not go line by line (no Stripe Tax lines stored) takes the
// invoice's tax ratio of its total, rounded down, and the note that returns
// the last of the invoice takes the rest of the tax, so the notes together
// reverse exactly the tax the invoice collected. After a bank's return, which
// reverses no tax, the last note takes only its share: the rest would reverse
// the bank's share too. An invoice with no tax gives notes with none.
func TestSplitNote_Flat(t *testing.T) {
	// 82.60 = 70.00 net + 12.60 IGST (18%).
	taxed := cardInvoice()
	taxed.Currency, taxed.TotalAmountCents, taxed.AmountPaidCents, taxed.TaxAmountCents = "INR", 8260, 8260, 1260
	untaxed := cardInvoice()
	untaxed.TotalAmountCents, untaxed.AmountPaidCents, untaxed.TaxAmountCents = 10000, 10000, 0
	refunded := []domain.CreditNote{{Status: domain.CreditNoteIssued, SubtotalCents: 221, TaxAmountCents: 39, TotalCents: 260}}
	byBank := []domain.CreditNote{{Status: domain.CreditNoteIssued, SubtotalCents: 260, TotalCents: 260, ReturnedByBank: true}}
	for _, tc := range []struct {
		name     string
		inv      domain.Invoice
		total    int64
		existing []domain.CreditNote
		wantTax  int64
	}{
		{name: "a first part: floor(1260 × 260 / 8260)", inv: taxed, total: 260, wantTax: 39},
		{name: "a part that leaves some: floor(1260 × 4000 / 8260)", inv: taxed, total: 4000, wantTax: 610},
		{name: "the last part takes the rest: 1260 − 39, not 1220", inv: taxed, total: 8000, existing: refunded, wantTax: 1221},
		{name: "the last part after a bank's return: floor(1260 × 8000 / 8260), not 1260", inv: taxed, total: 8000, existing: byBank, wantTax: 1220},
		{name: "no tax on the invoice", inv: untaxed, total: 3000, wantTax: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := splitNote(tc.inv, domain.InvoiceTaxRecord{}, tc.total, tc.existing)
			if err != nil {
				t.Fatalf("splitNote: %v", err)
			}
			if got.tax != tc.wantTax || got.net != tc.total-tc.wantTax || got.lines != nil {
				t.Errorf("got %+v; want tax %d of %d and no lines", got, tc.wantTax, tc.total)
			}
		})
	}
}

// The note's number comes from the generator on the note's transaction. A
// failed allocation fails the note, with no number made up in its place (a
// timestamp number once was, out of order and able to collide), and a
// service with no generator wired says so.
func TestNextNumberTx(t *testing.T) {
	if n, err := nextNumberTx(context.Background(), nil, "t1", &fakeCNNumbers{}); err != nil || n != "CN-TEST-0001" {
		t.Errorf("number %q, err %v; want CN-TEST-0001", n, err)
	}
	if _, err := nextNumberTx(context.Background(), nil, "t1", &fakeCNNumbers{err: errors.New("sequence unavailable")}); err == nil || !strings.Contains(err.Error(), "allocate credit note number") {
		t.Errorf("a failed allocation: err = %v, want it wrapped", err)
	}
	if _, err := nextNumberTx(context.Background(), nil, "t1", nil); err == nil || !strings.Contains(err.Error(), "not wired") {
		t.Errorf("no generator: err = %v, want the not-wired error", err)
	}
}
