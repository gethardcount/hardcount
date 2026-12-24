package creditnote

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tax"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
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
		svc := testparts.Fill(NewService(liveStore{store}, invoices, nil, nil))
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

// endsTheRequest is Stripe Tax answering a first try as the request ends.
type endsTheRequest struct{ cancel context.CancelFunc }

func (r endsTheRequest) ReverseTax(_ context.Context, _ string, req tax.ReversalRequest) (*tax.ReversalResult, error) {
	r.cancel()
	return &tax.ReversalResult{TransactionID: "tx_reversal_" + req.CreditNoteID}, nil
}

// The first try's reversal is stored also when the request ends as Stripe
// Tax answers: Stripe has made it.
func TestIssue_ReversalAnsweredAsTheRequestEnds_IsSaved(t *testing.T) {
	store := newMemStore()
	inv := domain.Invoice{ID: "inv_1", TenantID: "t1", TaxTransactionID: "tx_upstream"}
	store.notes["cn_1"] = domain.CreditNote{ID: "cn_1", TenantID: "t1", InvoiceID: "inv_1", Status: domain.CreditNoteIssued,
		TaxReversalPending: true, TotalCents: 1000, RefundAmountCents: 1000, StripeRefundID: "re_1"}
	svc := testparts.Fill(NewService(liveStore{store}, &memInvoiceReader{invoices: map[string]domain.Invoice{"inv_1": inv}}, nil, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.SetTaxReverser(endsTheRequest{cancel})
	if _, err := svc.callStripeAfterIssue(ctx, "t1", store.notes["cn_1"], inv); err != nil {
		t.Fatalf("legs after the issue: %v", err)
	}
	if got := store.notes["cn_1"]; got.TaxTransactionID != "tx_reversal_cn_1" || got.TaxReversalPending {
		t.Errorf("reversal %q, pending %v; want tx_reversal_cn_1 stored and the marker cleared", got.TaxTransactionID, got.TaxReversalPending)
	}
}
