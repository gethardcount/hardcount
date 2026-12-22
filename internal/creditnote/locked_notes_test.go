package creditnote

import (
	"context"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
)

// TestInsertNoteTx_NeedsItsInvoicesLock: the insert refuses a LockedNotes
// that LockNotesTx did not make, or made for another invoice, before it uses
// the transaction. The store and transaction here are nil, so a missing
// refusal panics.
func TestInsertNoteTx_NeedsItsInvoicesLock(t *testing.T) {
	store := NewPostgresStore(nil)
	for name, c := range map[string]struct {
		locked    LockedNotes
		invoiceID string
	}{
		"no lock":                {LockedNotes{}, "hc_inv_1"},
		"no lock and no invoice": {LockedNotes{}, ""},
		"another invoice's lock": {LockedNotes{invoiceID: "hc_inv_2"}, "hc_inv_1"},
	} {
		if _, err := store.InsertNoteTx(context.Background(), nil, "t1", c.locked, givenNumber("CN-1"), domain.CreditNote{InvoiceID: c.invoiceID}, nil); err == nil {
			t.Errorf("%s: the note was inserted, want a refusal", name)
		}
	}
}
