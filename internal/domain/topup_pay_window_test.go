package domain

import (
	"testing"
	"time"
)

// Only an unpaid top-up has a pay window, and it closes 60 days after the
// top-up was made, to the instant.
func TestInvoice_TopupTooOld(t *testing.T) {
	made := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	topup := Invoice{Status: InvoiceDraft, BillingReason: BillingReasonTopup, CreatedAt: made}
	finalized := Invoice{Status: InvoiceFinalized, BillingReason: BillingReasonManual, CreatedAt: made}
	for _, tc := range []struct {
		name string
		inv  Invoice
		at   time.Time
		want bool
	}{
		{name: "top-up, a second before 60 days", inv: topup, at: made.Add(TopupPayWindow - time.Second)},
		{name: "top-up, at 60 days", inv: topup, at: made.Add(TopupPayWindow), want: true},
		{name: "finalized invoice, at 61 days", inv: finalized, at: made.AddDate(0, 0, 61)},
	} {
		if got := tc.inv.TopupTooOld(tc.at); got != tc.want {
			t.Errorf("%s: TopupTooOld = %v, want %v", tc.name, got, tc.want)
		}
	}
}
