package creditnote

import (
	"context"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// A void reverses the invoice's tax minus what ISSUED credit notes already
// reversed. A draft reversed nothing, and is voided when it next meets the
// voided invoice, so it must not be subtracted — counting it under-reversed
// the tenant's output tax by the draft's share.
func TestIssuedCreditedCents_CountsOnlyIssued(t *testing.T) {
	store := newMemStore()
	for id, st := range map[string]domain.CreditNoteStatus{
		"cn_issued": domain.CreditNoteIssued,
		"cn_draft":  domain.CreditNoteDraft,
		"cn_voided": domain.CreditNoteVoided,
	} {
		store.notes[id] = domain.CreditNote{ID: id, TenantID: "t1", InvoiceID: "inv_1", Status: st, TotalCents: 1000}
	}
	s := testparts.Fill(NewService(store, &memInvoiceReader{invoices: map[string]domain.Invoice{}}, nil, nil))
	got, err := s.IssuedCreditedCents(context.Background(), "t1", "inv_1")
	if err != nil {
		t.Fatalf("IssuedCreditedCents: %v", err)
	}
	if got != 1000 {
		t.Errorf("issued credited = %d, want 1000 (the issued note only; the draft has reversed no tax)", got)
	}
}
