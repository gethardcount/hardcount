package creditnote

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tax"
)

// hangingReverser hangs its first call until the context ends.
type hangingReverser struct{ calls int }

func (h *hangingReverser) ReverseTax(ctx context.Context, _ string, req tax.ReversalRequest) (*tax.ReversalResult, error) {
	if h.calls++; h.calls == 1 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &tax.ReversalResult{TransactionID: "tx_reversal_" + req.CreditNoteID}, nil
}

// A reversal that gets no answer ends at rowBudget, and the sweep makes the
// next note's. In virtual time: with no limit the test ends as a deadlock.
func TestCreditNoteTaxReversal_HangingRow_TheNextIsMade(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newMemStore()
		invoices := &memInvoiceReader{invoices: map[string]domain.Invoice{
			"inv_1": {ID: "inv_1", TenantID: "t1", TaxTransactionID: "tx_upstream"},
		}}
		store.invoices = invoices
		for _, id := range []string{"cn_1", "cn_2"} {
			store.notes[id] = domain.CreditNote{ID: id, TenantID: "t1", InvoiceID: "inv_1", Status: domain.CreditNoteIssued, TaxReversalPending: true, TotalCents: 1000}
		}
		svc := NewService(store, invoices, nil)
		svc.SetTaxReverser(&hangingReverser{})
		if n, errs := svc.RetryPendingCreditNoteTaxReversal(postgres.WithLivemode(context.Background(), true), 50); n != 1 || len(errs) != 1 {
			t.Errorf("%d reversed, errors %v; want 1 and the hanging note's", n, errs)
		}
		made := 0
		for _, cn := range store.notes {
			if cn.TaxTransactionID != "" && !cn.TaxReversalPending {
				made++
			}
		}
		if made != 1 {
			t.Errorf("%d reversals stored, want 1", made)
		}
	})
}
