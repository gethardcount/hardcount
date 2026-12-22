package invoice_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/tax"
)

// The credit notes of a taxed top-up. No top-up carries tax yet, so the test
// writes it on one: Bob pays $120, $100 + $20 tax, for $100 of credit. A note
// that gives back part of the sale carries the top-up's tax on its total and
// reverses it at Stripe. A lost dispute reverses no tax (ADR-080's 2026-12-09
// amendment).

// taxReversals is Stripe Tax's reversal call: it records the gross amount of
// each reversal.
type taxReversals struct {
	mu    sync.Mutex
	gross []int64
}

func (r *taxReversals) ReverseTax(_ context.Context, _ string, req tax.ReversalRequest) (*tax.ReversalResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gross = append(r.gross, req.GrossAmountCents)
	return &tax.ReversalResult{TransactionID: fmt.Sprintf("tx_rev_%d", len(r.gross))}, nil
}

func (r *taxReversals) sent() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int64(nil), r.gross...)
}

// taxedTopup buys $100 of credit for $100 + $20 tax by card, with the Stripe
// Tax transaction its payment records, then uses `used` of the credit. The
// rig's notes reverse tax through the returned reversals.
func (r *outsideRig) taxedTopup(t *testing.T, used int64) (domain.Invoice, string, *taxReversals) {
	t.Helper()
	r.n++
	inv := r.h.createTopup(t, r.ctx, "USD", 10000, 10000)
	execBypassStamp(t, r.h.db, `UPDATE invoices SET tax_amount_cents = 2000, total_amount_cents = 12000,
		amount_due_cents = 12000, tax_provider = 'stripe_tax', tax_transaction_id = 'tx_' || id WHERE id = $1`, inv.ID)
	pi := fmt.Sprintf("pi_tax_%d", r.n)
	payByCard(t, r.h, r.ctx, inv.ID, pi)
	if used > 0 {
		drain(t, r.h, r.ctx, used, 600+r.n)
	}
	reversals := &taxReversals{}
	r.svc.SetTaxReverser(reversals)
	paid, err := r.h.invStore.Get(r.ctx, r.h.tenantID, inv.ID)
	if err != nil || paid.AmountPaidCents != 12000 || paid.TaxAmountCents != 2000 {
		t.Fatalf("taxed top-up: paid %d, tax %d, err %v; want 12000 paid with 2000 tax", paid.AmountPaidCents, paid.TaxAmountCents, err)
	}
	return paid, pi, reversals
}

func wantNote(t *testing.T, cn domain.CreditNote, net, taxCents, total int64) {
	t.Helper()
	if cn.SubtotalCents != net || cn.TaxAmountCents != taxCents || cn.TotalCents != total {
		t.Errorf("note %d net + %d tax = %d, want %d + %d = %d", cn.SubtotalCents, cn.TaxAmountCents, cn.TotalCents, net, taxCents, total)
	}
}

func wantReversals(t *testing.T, got []int64, want ...int64) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(append([]int64{}, want...)) {
		t.Errorf("tax reversals sent %v, want %v", got, want)
	}
}

// Refunding the $40 of unused credit pays back $48 at the price paid, which
// is $40 + $8 of the top-up's tax, and reverses $48 at Stripe.
// Mutation: the refund's note with subtotal = total and no tax.
func TestTopupNote_UnusedCreditRefundCarriesTheTopupsTax(t *testing.T) {
	r := newOutsideRig(t, "Topup Note Tax Unused Credit Refund")
	inv, _, reversals := r.taxedTopup(t, 6000)

	cn, err := r.refundUnusedCredit(creditnote.UnusedCreditRefundInput{InvoiceID: inv.ID, AllUnusedCredit: true})
	if err != nil {
		t.Fatalf("refund: %v", err)
	}
	wantNote(t, cn, 4000, 800, 4800)
	if cn.CreditTakenBackCents != 4000 {
		t.Errorf("credit taken back %d, want 4000", cn.CreditTakenBackCents)
	}
	wantReversals(t, reversals.sent(), 4800)
}

// A $48 refund made in Stripe is recorded as $40 + $8 tax and reverses $48.
// Mutation: issueRefundNoteTx with no tax split.
func TestTopupNote_RefundMadeInStripeCarriesTheTopupsTax(t *testing.T) {
	r := newOutsideRig(t, "Topup Note Tax Stripe Refund")
	inv, pi, reversals := r.taxedTopup(t, 6000)

	row := r.refund(t, inv.ID, pi, 4800, domain.StripeRefundSucceeded)
	wantNote(t, r.note(t, inv.ID, row.CreditNoteID), 4000, 800, 4800)
	wantReversals(t, reversals.sent(), 4800)
}

// The bank takes the $120 back. Its note returns $120 with no tax and is not
// marked for a tax reversal, whatever credit was used: the tax on the payment
// stays reported, as with Stripe's own disputes.
// Mutation: issue the bank's note with reverseTax true.
func TestTopupNote_LostDisputeReversesNoTax(t *testing.T) {
	r := newOutsideRig(t, "Topup Note Tax Lost Dispute")
	for _, tc := range []struct {
		name           string
		used, takeBack int64
	}{
		{"part of the credit used", 6000, 4000},
		{"all of it used", 10000, 0},
		{"none of it used", 0, 10000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv, pi, reversals := r.taxedTopup(t, tc.used)
			d := r.dispute(t, fmt.Sprintf("du_tax_%d", r.n), pi, domain.DisputeLost, 12000, "usd")
			cn := r.note(t, inv.ID, d.CreditNoteID)
			wantNote(t, cn, 12000, 0, 12000)
			if cn.CreditTakenBackCents != tc.takeBack || cn.TaxReversalPending {
				t.Errorf("credit taken back %d, marked for a tax reversal %v; want %d, not marked", cn.CreditTakenBackCents, cn.TaxReversalPending, tc.takeBack)
			}
			wantReversals(t, reversals.sent())
		})
	}
}

// The bank takes $50 back while no credit is used, then the rest is refunded
// another way. The bank's note keeps its share of the tax reported, so the
// refund of the last $70 takes floor(2000 × 7000 / 12000) = $11.66 of tax,
// not the $20 "rest".
// Mutation: let the note that returns the rest take the rest of the tax even
// after a bank's return.
func TestTopupNote_AfterAPartialLossTheLastNoteTakesOnlyItsShare(t *testing.T) {
	r := newOutsideRig(t, "Topup Note Tax Partial Loss")
	inv, pi, reversals := r.taxedTopup(t, 0)
	d := r.dispute(t, "du_tax_partial", pi, domain.DisputeLost, 5000, "usd")
	wantNote(t, r.note(t, inv.ID, d.CreditNoteID), 5000, 0, 5000)

	refund, oob := int64(0), int64(7000)
	cn, err := r.refundUnusedCredit(creditnote.UnusedCreditRefundInput{InvoiceID: inv.ID, AllUnusedCredit: true, RefundAmountCents: &refund, OutOfBandAmountCents: &oob})
	if err != nil {
		t.Fatalf("refund of the rest: %v", err)
	}
	wantNote(t, cn, 5834, 1166, 7000)
	wantReversals(t, reversals.sent(), 7000)
}
