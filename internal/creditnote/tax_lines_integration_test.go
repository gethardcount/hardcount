package creditnote_test

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/tax"
)

// linesInvoice makes a paid Stripe Tax invoice of 106.61 with 6.61 tax and
// stores its committed transaction with three lines: 54.13 (4.13 tax), 32.48
// (2.48 tax) and 20.00 with no tax.
func (f *reversalFixture) linesInvoice(num string) (domain.Invoice, []domain.TaxTransactionLine) {
	f.t.Helper()
	inv := f.invoice(num, "stripe_tax", 661, "")
	lines := []domain.TaxTransactionLine{
		{ID: "tax_li_a", Ref: "line_0", AmountCents: 5000, TaxCents: 413},
		{ID: "tax_li_b", Ref: "line_1", AmountCents: 3000, TaxCents: 248},
		{ID: "tax_li_c", Ref: "line_2", AmountCents: 2000},
	}
	if err := f.invoices.SetTaxTransaction(f.ctx, f.tenantID, inv.ID, "tx_"+num, lines); err != nil {
		f.t.Fatalf("store the commit of %s: %v", num, err)
	}
	return inv, lines
}

// recordRefundAs records the refund made in Stripe refundID of cents on inv,
// as RecordStripeRefund does from its webhook.
func (f *reversalFixture) recordRefundAs(svc *creditnote.Service, inv domain.Invoice, refundID string, cents int64) (string, error) {
	at := time.Now().UTC().Truncate(time.Second)
	res, err := svc.RecordStripeRefund(f.ctx, f.tenantID, domain.StripeRefundSnapshot{
		StripeEventID: "evt_" + refundID, EventAt: at, StripeRefundID: refundID,
		StripePaymentIntentID: inv.StripePaymentIntentID, AmountCents: cents, Currency: "usd",
		Status: domain.StripeRefundSucceeded, CreatedAt: at,
	})
	return res.CreditNoteID, err
}

// The lines a commit stores with the transaction id are what a note's tax is
// split over. A second commit of the same transaction whose read of the
// lines failed keeps them. The split is stored with the note, and its
// reversal sends it line by line against the invoice's transaction: on the
// first try, and the same request again from the sweep when that try fails.
func TestTaxLines_TheCommitsLinesSplitTheNote(t *testing.T) {
	f := newReversalFixture(t, "CN Tax Lines")
	inv, _ := f.linesInvoice("INV-LINES-1")
	if err := f.invoices.SetTaxTransaction(f.ctx, f.tenantID, inv.ID, "tx_INV-LINES-1", nil); err != nil {
		t.Fatalf("second commit with no lines: %v", err)
	}
	rev := &firstTryFails{id: "tx_rev_lines"}
	svc := f.recorder(rev)
	cn := f.recordRefund(svc, inv, 4000)

	// 40.00 shares as 20.31, 12.19 and 7.50; tax 1.55 and 0.93 (worked in
	// TestSplitNote_ComparedWithTheFlatSplit's way).
	want := []domain.CreditNoteTaxLine{
		{LineID: "tax_li_a", LineRef: "line_0", AmountCents: 1876, TaxCents: 155},
		{LineID: "tax_li_b", LineRef: "line_1", AmountCents: 1126, TaxCents: 93},
		{LineID: "tax_li_c", LineRef: "line_2", AmountCents: 750},
	}
	if cn.TaxAmountCents != 248 || cn.TaxReversalMode() != domain.TaxReversalLines || !reflect.DeepEqual(cn.TaxLines, want) {
		t.Fatalf("stored note: tax %d, mode %s, lines %+v; want 248, lines, %+v", cn.TaxAmountCents, cn.TaxReversalMode(), cn.TaxLines, want)
	}
	if !cn.TaxReversalPending || cn.TaxTransactionID != "" || cn.TaxReversalError == "" {
		t.Fatalf("after the failed first try: pending %v, reversal %q, error %q; want pending, none and the failure", cn.TaxReversalPending, cn.TaxTransactionID, cn.TaxReversalError)
	}
	f.dueNow(cn.ID)
	svc.RetryPendingCreditNoteTaxReversal(f.ctx, 50)
	if got := f.note(cn.ID).TaxTransactionID; got != "tx_rev_lines" {
		t.Errorf("reversal id after the sweep %q, want tx_rev_lines", got)
	}

	wantLines := []tax.ReversalLine{
		{OriginalLineID: "tax_li_a", Reference: "line_0", AmountCents: 1876, TaxCents: 155},
		{OriginalLineID: "tax_li_b", Reference: "line_1", AmountCents: 1126, TaxCents: 93},
		{OriginalLineID: "tax_li_c", Reference: "line_2", AmountCents: 750},
	}
	reqs := rev.sentFor(cn.ID)
	if len(reqs) != 2 {
		t.Fatalf("reversal requests for the note = %+v, want the first try and the sweep's", reqs)
	}
	for _, req := range reqs {
		if req.OriginalTransactionID != "tx_INV-LINES-1" || req.Mode != tax.ReversalModePartial || !reflect.DeepEqual(req.Lines, wantLines) {
			t.Errorf("reversal = %+v, want partial against tx_INV-LINES-1 with %+v", req, wantLines)
		}
	}
}

// firstTryFails fails the first reversal it is sent and answers the rest,
// keeping every request.
type firstTryFails struct {
	id       string
	requests []tax.ReversalRequest
}

func (r *firstTryFails) ReverseTax(_ context.Context, _ string, req tax.ReversalRequest) (*tax.ReversalResult, error) {
	r.requests = append(r.requests, req)
	if len(r.requests) == 1 {
		return nil, errors.New("stripe: 503 service unavailable")
	}
	return &tax.ReversalResult{TransactionID: r.id}, nil
}

// sentFor is the requests sent for one note: the sweep also re-drives
// other tests' pending notes on the shared database.
func (r *firstTryFails) sentFor(noteID string) []tax.ReversalRequest {
	var out []tax.ReversalRequest
	for _, req := range r.requests {
		if req.CreditNoteID == noteID {
			out = append(out, req)
		}
	}
	return out
}

// Two refunds recorded at once on one invoice take turns under its
// credit-note lock: the second note splits over what the first left. They
// add up to the invoice, so together they close every line exactly and give
// back all its tax, whichever went first.
func TestTaxLines_TwoNotesAtOnceTakeTurns(t *testing.T) {
	f := newReversalFixture(t, "CN Tax Lines Race")
	inv, lines := f.linesInvoice("INV-LINES-2")
	svc := f.recorder(&lockedReverser{})

	var wg sync.WaitGroup
	ids, errs := make([]string, 2), make([]error, 2)
	for i, cents := range []int64{4000, 6661} {
		wg.Go(func() { ids[i], errs[i] = f.recordRefundAs(svc, inv, "re_race_"+string(rune('a'+i)), cents) })
	}
	wg.Wait()

	gross, taxLeft := map[string]int64{}, map[string]int64{}
	for _, l := range lines {
		gross[l.ID], taxLeft[l.ID] = l.GrossCents(), l.TaxCents
	}
	var noteTax int64
	for i, id := range ids {
		if errs[i] != nil {
			t.Fatalf("record refund %d: %v", i, errs[i])
		}
		cn := f.note(id)
		if cn.TaxLines == nil {
			t.Fatalf("note %s went flat", cn.CreditNoteNumber)
		}
		noteTax += cn.TaxAmountCents
		for _, s := range cn.TaxLines {
			gross[s.LineID] -= s.AmountCents + s.TaxCents // every line here is exclusive
			taxLeft[s.LineID] -= s.TaxCents
		}
	}
	for _, l := range lines {
		if gross[l.ID] != 0 || taxLeft[l.ID] != 0 {
			t.Errorf("line %s left with %d gross and %d tax, want closed", l.ID, gross[l.ID], taxLeft[l.ID])
		}
	}
	if noteTax != 661 {
		t.Errorf("notes' tax %d, want the invoice's 661", noteTax)
	}
}

// lockedReverser answers every reversal, from any goroutine.
type lockedReverser struct {
	mu sync.Mutex
	n  int
}

func (r *lockedReverser) ReverseTax(_ context.Context, _ string, req tax.ReversalRequest) (*tax.ReversalResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.n++
	return &tax.ReversalResult{TransactionID: "tx_rev_" + req.CreditNoteID}, nil
}
