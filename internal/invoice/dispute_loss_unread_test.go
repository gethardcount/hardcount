package invoice

import (
	"context"
	"database/sql"
	"errors"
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

// TestRecordLossTx_FailsUntilTheNoteCanBeWritten: a loss that takes a
// top-up's credit back fails while its credit note cannot be written: the
// usage was not read, or the top-up's payment is not recorded yet. A loss
// that takes back no credit, and never will, is recorded as it is.
func TestRecordLossTx_FailsUntilTheNoteCanBeWritten(t *testing.T) {
	topup := func(status domain.InvoiceStatus) domain.Invoice {
		return domain.Invoice{ID: "inv_topup", BillingReason: domain.BillingReasonTopup, Status: status,
			StripePaymentIntentID: "pi_topup", Currency: "USD"}
	}
	// The one anomaly an unpaid top-up can hold: its own payment was charged
	// in another currency, so a dispute on it is in that currency too.
	mismatched := topup(domain.InvoiceDraft)
	mismatched.PaymentAnomalyKind, mismatched.PaymentAnomalyPaymentIntentID = domain.EventPaymentCurrencyMismatch, "pi_topup"
	unread := errors.New("not read")
	for _, tc := range []struct {
		name     string
		inv      domain.Invoice
		currency string
		fails    bool
	}{
		{"paid, the usage not read", topup(domain.InvoicePaid), "usd", true},
		{"not paid yet", topup(domain.InvoiceDraft), "usd", true},
		{"not paid yet, charged and disputed in another currency", mismatched, "eur", false},
		{"voided", topup(domain.InvoiceVoided), "usd", false},
		{"not a top-up", domain.Invoice{ID: "inv_one_off", BillingReason: domain.BillingReasonManual, Status: domain.InvoiceFinalized, StripePaymentIntentID: "pi_topup", Currency: "USD"}, "usd", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			notes := &takeBackCounter{}
			s := &PostgresStore{}
			s.SetDisputeLossRecorder(notes)
			d := domain.InvoiceDispute{StripeDisputeID: "du_topup", StripePaymentIntentID: "pi_topup", Currency: tc.currency, Status: domain.DisputeLost}
			got, err := s.recordLossTx(context.Background(), nil, "tenant", tc.inv, d, 0, unread)
			if (err != nil) != tc.fails || got.CreditNoteID != "" || notes.calls != 0 {
				t.Errorf("recordLossTx = note %q, %v, %d notes asked for; want an error: %v, and no note", got.CreditNoteID, err, notes.calls, tc.fails)
			}
		})
	}
}
