package billing

import (
	"context"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// A usage invoice is paid from credit only: with a card on file and Stripe
// connected, the sweep applies credit and charges no card. Credit that pays
// it in full settles it, and no invoice email is sent. Credit that falls
// short leaves it queued with what is left due, its hold released, and its
// customer emailed the invoice once across two sweeps. Mutations: drop the
// PaidFromCreditOnly branch (the card is charged); decide the email before
// the credit (the settled invoice is emailed).
func TestCollectQueuedInvoices_UsageInvoice_PaidFromCreditOnly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		credit int64
		paid   bool
		emails int
	}{
		{"credit pays it in full", 1000, true, 0},
		{"credit falls short", 400, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			applier := &fakeCreditApplier{applyCents: tc.credit}
			inv, charger, engine := retryHarness(t, applier)
			inv.invoices[0].BillingReason = domain.BillingReasonSubscriptionCycle
			emailer := &fakeInvoiceEmailer{}
			engine.SetStripeReadiness(fakeStripeReadiness{connected: true})
			engine.SetInvoiceEmailer(emailer)
			ctx := postgres.WithLivemode(context.Background(), true)
			for i := range 2 {
				if _, errs := engine.CollectQueuedInvoices(ctx, 50, nil); len(errs) != 0 {
					t.Fatalf("sweep %d: %v", i+1, errs)
				}
				applier.applyCents = 0 // the first sweep drew all the credit there was
			}
			if len(charger.got) != 0 {
				t.Fatalf("a card was charged %d times", len(charger.got))
			}
			if len(emailer.sent) != tc.emails {
				t.Fatalf("invoice emails %v, want %d", emailer.sent, tc.emails)
			}
			row := inv.invoices[0]
			if tc.paid {
				if row.Status != domain.InvoicePaid {
					t.Errorf("status %s, want paid", row.Status)
				}
				return
			}
			if row.Status != domain.InvoiceFinalized || row.PaymentStatus != domain.PaymentPending || !row.AutoChargePending ||
				row.AmountDueCents != 600 || inv.holdSet("inv_1") {
				t.Errorf("got %s/%s queued=%v due=%d hold=%v; want finalized/pending, queued, 600 due, no hold",
					row.Status, row.PaymentStatus, row.AutoChargePending, row.AmountDueCents, inv.holdSet("inv_1"))
			}
		})
	}
}
