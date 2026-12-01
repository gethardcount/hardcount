package creditnote

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tax"
)

// lateReverser answers the first reversal when the row's time is used up.
type lateReverser struct{ calls int }

func (h *lateReverser) ReverseTax(ctx context.Context, _ string, req tax.ReversalRequest) (*tax.ReversalResult, error) {
	h.calls++
	if h.calls == 1 {
		<-ctx.Done()
	}
	return &tax.ReversalResult{TransactionID: "tx_reversal_" + req.CreditNoteID}, nil
}

// liveStore fails the save of a reversal on an ended context, as the store does.
type liveStore struct{ *memStore }

func (s liveStore) SetTaxTransaction(ctx context.Context, tenantID, id, txID string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return s.memStore.SetTaxTransaction(ctx, tenantID, id, txID)
}

// A reversal that Stripe makes as the row's time ends is still saved, and the
// sweep makes the next note's. In virtual time.
func TestCreditNoteTaxReversal_AnsweredAtTheEnd_IsSaved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newMemStore()
		invoices := &memInvoiceReader{invoices: map[string]domain.Invoice{
			"inv_1": {ID: "inv_1", TenantID: "t1", TaxTransactionID: "tx_upstream"},
		}}
		store.invoices = invoices
		for _, id := range []string{"cn_1", "cn_2"} {
			store.notes[id] = domain.CreditNote{ID: id, TenantID: "t1", InvoiceID: "inv_1", Status: domain.CreditNoteIssued, TaxReversalPending: true, TotalCents: 1000}
		}
		svc := NewService(liveStore{store}, invoices, nil)
		svc.SetTaxReverser(&lateReverser{})
		if n, errs := svc.RetryPendingCreditNoteTaxReversal(postgres.WithLivemode(context.Background(), true), 50); n != 2 || len(errs) != 0 {
			t.Errorf("%d reversed, errors %v; want both notes", n, errs)
		}
		for id, cn := range store.notes {
			if cn.TaxTransactionID == "" || cn.TaxReversalPending {
				t.Errorf("%s: reversal %q, pending %v; want it stored", id, cn.TaxTransactionID, cn.TaxReversalPending)
			}
		}
	})
}
