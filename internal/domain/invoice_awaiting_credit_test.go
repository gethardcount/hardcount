package domain

import "testing"

// Credit does not cover a usage invoice yet while it is open with an amount
// due. The hosted page, the PDF and the dashboard (awaitingCredit in
// web-v2/src/lib/invoiceTerminal.ts) read the same rule.
func TestInvoice_AwaitingCredit(t *testing.T) {
	owed := Invoice{Status: InvoiceFinalized, BillingReason: BillingReasonSubscriptionCycle, AmountDueCents: 400}
	for _, tc := range []struct {
		name string
		inv  func(Invoice) Invoice
		want bool
	}{
		{"open with an amount due", func(i Invoice) Invoice { return i }, true},
		{"nothing due", func(i Invoice) Invoice { i.AmountDueCents = 0; return i }, false},
		{"voided", func(i Invoice) Invoice { i.Status = InvoiceVoided; return i }, false},
		{"an operator's invoice", func(i Invoice) Invoice { i.BillingReason = BillingReasonManual; return i }, false},
	} {
		if got := tc.inv(owed).AwaitingCredit(); got != tc.want {
			t.Errorf("%s: AwaitingCredit = %v, want %v", tc.name, got, tc.want)
		}
	}
}
