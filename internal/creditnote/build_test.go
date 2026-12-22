package creditnote

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// A create with no refund made in Stripe is refused before it reads
// anything: no credit note lowers an invoice or adds credit now. The
// message names what to do instead, and nothing is stored.
func TestCreate_RefusesANoteWithoutARefund(t *testing.T) {
	inv := cardInvoice()
	store := newMemStore()
	svc := NewService(store, &memInvoiceReader{invoices: map[string]domain.Invoice{inv.ID: inv}}, nil)
	svc.SetNumberGenerator(&fakeCNNumbers{})

	for name, id := range map[string]string{"no stripe_refund_id": "", "a blank one": "  "} {
		_, err := svc.Create(context.Background(), "t1", CreateInput{
			InvoiceID: inv.ID, Reason: "billing error", StripeRefundID: id,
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
	if _, err := svc.Create(context.Background(), "t1", CreateInput{Reason: "billing error"}); errs.Field(err) != "invoice_id" {
		t.Errorf("no invoice_id: err = %v, want it required", err)
	}
	if len(store.notes) != 0 {
		t.Errorf("%d credit notes stored, want none", len(store.notes))
	}
}

// A refund the operator records must fit what the invoice's documents leave
// and what its card payment has left to refund. Each refusal names the refund
// and says what is left; a note whose own card refund failed still counts,
// and the refusal then says how that ends.
func TestLinkedRefundFits(t *testing.T) {
	failed := []domain.CreditNote{{CreditNoteNumber: "CN-F", Status: domain.CreditNoteIssued, TotalCents: 6000, RefundAmountCents: 6000, RefundStatus: domain.RefundFailed}}
	noted := []domain.CreditNote{{Status: domain.CreditNoteIssued, TotalCents: 5000, OutOfBandAmountCents: 5000}}
	for _, tc := range []struct {
		name   string
		amount int64
		notes  []domain.CreditNote
		card   cardRoom
		want   []string // in the refusal; none: it fits
	}{
		{name: "all that is left", amount: 4000, notes: noted, card: cardRoom{CardRefunds: CardRefunds{StripeCents: 1000}, refundable: 9000}},
		{name: "a cent over the documents", amount: 4001, notes: noted, card: cardRoom{CardRefunds: CardRefunds{StripeCents: 1000}, refundable: 9000},
			want: []string{"($40.01)", "left to credit ($40.00)", "$50.00 already credited by credit notes", "$10.00 by refunds made in Stripe"}},
		{name: "a cent over the card", amount: 3001, card: cardRoom{CardRefunds: CardRefunds{NotesCents: 1000}, refundable: 3000},
			want: []string{"($30.01)", "left to refund ($30.00)", "$10.00 already refunded by credit notes"}},
		{name: "beside a failed card refund", amount: 6000, notes: failed, card: cardRoom{CardRefunds: CardRefunds{NotesCents: 6000}, refundable: 4000},
			want: []string{"left to credit ($40.00)", "Credit note CN-F counts here although its card refund failed."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv := domain.Invoice{TotalAmountCents: 10000, AmountPaidCents: 10000, Currency: "USD"}
			err := linkedRefundFits(inv, tc.amount, tc.notes, tc.card)
			if len(tc.want) == 0 {
				if err != nil {
					t.Fatalf("err = %v, want it to fit", err)
				}
				return
			}
			if errs.Field(err) != "stripe_refund_id" {
				t.Fatalf("err = %v, want refused on stripe_refund_id", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("message %q does not say %q", err.Error(), w)
				}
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
