package invoice

import (
	"context"
	"database/sql"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
)

// takeBackCounter counts the credit notes a lost dispute asks for.
type takeBackCounter struct{ calls int }

func (c *takeBackCounter) UnbilledUsageCents(context.Context, string, domain.Invoice) (int64, error) {
	return 0, nil
}

func (c *takeBackCounter) TakeBackForLostDisputeTx(context.Context, *sql.Tx, string, domain.Invoice, domain.InvoiceDispute, int64) (string, error) {
	c.calls++
	return "", nil
}

// TestRecordLossTx_UnreadUsageWritesNoNote: a lost dispute on a paid top-up
// is recorded without its credit note when the customer's usage not invoiced
// yet was never read, as when the read fails. RecordStripeDispute skips that
// read when the invoice is not yet a paid top-up. The top-up can become paid
// before the lock.
func TestRecordLossTx_UnreadUsageWritesNoNote(t *testing.T) {
	notes := &takeBackCounter{}
	s := &PostgresStore{}
	s.SetDisputeLossRecorder(notes)
	inv := domain.Invoice{ID: "inv_topup", BillingReason: domain.BillingReasonTopup, Status: domain.InvoicePaid,
		StripePaymentIntentID: "pi_topup", Currency: "USD"}
	d := domain.InvoiceDispute{StripeDisputeID: "du_topup", StripePaymentIntentID: "pi_topup", Currency: "usd",
		Status: domain.DisputeLost}

	notRead := lossInput{}
	got, err := s.recordLossTx(context.Background(), nil, "tenant", inv, d, notRead)
	if err != nil || got.CreditNoteID != "" || notes.calls != 0 {
		t.Errorf("recordLossTx = note %q, %v, %d notes asked for; want the loss with no note", got.CreditNoteID, err, notes.calls)
	}
}
