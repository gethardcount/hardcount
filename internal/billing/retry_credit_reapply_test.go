package billing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// fakeCreditApplier drives the credit-before-charge contract in the retry
// sweep. applyCents is drained against the mock invoice's amount_due (capped),
// mirroring ApplyToInvoiceAtomic's min(due, balance) semantics; err simulates
// a failed application (DB blip).
type fakeCreditApplier struct {
	inv           *mockInvoices
	applyCents    int64
	err           error
	paidByAnother bool // another writer pays the invoice right after the apply
	calls         int
	at            []time.Time // the instant of each apply
}

func (f *fakeCreditApplier) ApplyToInvoiceAt(_ context.Context, _, _, invoiceID string, amountCents int64, at time.Time, _ ...string) (int64, error) {
	f.calls++
	f.at = append(f.at, at)
	if f.err != nil {
		return 0, f.err
	}
	deduct := min(f.applyCents, amountCents)
	for i, inv := range f.inv.invoices {
		if inv.ID == invoiceID {
			f.inv.invoices[i].AmountDueCents -= deduct
			if f.paidByAnother {
				f.inv.invoices[i].Status, f.inv.invoices[i].PaymentStatus = domain.InvoicePaid, domain.PaymentSucceeded
			}
		}
	}
	return deduct, nil
}

// CollectFromCredit runs collectorOver with f as its credit applier.
func (f *fakeCreditApplier) CollectFromCredit(ctx context.Context, tenantID, id string, at time.Time) (domain.Invoice, error) {
	return collectorOver{inv: f.inv, credits: f}.CollectFromCredit(ctx, tenantID, id, at)
}

// recordingCharger records each invoice it is asked to charge. With store set
// it also records the success on the row (payment_status='succeeded'), as the
// real charger's settle does.
type recordingCharger struct {
	got   []domain.Invoice
	store *mockInvoices
}

func (c *recordingCharger) ChargeInvoice(_ context.Context, _ string, inv domain.Invoice, _ domain.ChargeHold, _, _ string) (domain.Invoice, error) {
	c.got = append(c.got, inv)
	c.store.stampPaymentStatus(inv.ID, domain.PaymentSucceeded)
	inv.Status, inv.PaymentStatus = domain.InvoicePaid, domain.PaymentSucceeded
	return inv, nil
}

// unfinishedCharger answers as the real charger does when Stripe took the
// charge and has not finished it: the invoice, unknown, and no error.
type unfinishedCharger struct{}

func (unfinishedCharger) ChargeInvoice(_ context.Context, _ string, inv domain.Invoice, _ domain.ChargeHold, _, _ string) (domain.Invoice, error) {
	inv.PaymentStatus = domain.PaymentUnknown
	return inv, nil
}

// A charge with no result yet counts as neither charged nor failed.
func TestCollectQueuedInvoices_ChargeWithNoResultYetIsNotCounted(t *testing.T) {
	_, _, engine := retryHarness(t, nil)
	engine.charger = unfinishedCharger{}
	charged, errs := engine.CollectQueuedInvoices(postgres.WithLivemode(context.Background(), true), 50, nil)
	if charged != 0 || len(errs) != 0 {
		t.Errorf("charged/errs: got %d/%v, want 0/none", charged, errs)
	}
}

func pendingInvoice() domain.Invoice {
	return domain.Invoice{
		ID: "inv_1", TenantID: "t1", CustomerID: "cus_1",
		Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending,
		TaxFacts: domain.TaxFacts{TaxStatus: domain.InvoiceTaxOK}, InvoiceNumber: "HC-1",
		AutoChargePending: true, AmountDueCents: 1000,
	}
}

func retryHarness(t *testing.T, applier *fakeCreditApplier) (*mockInvoices, *recordingCharger, *Engine) {
	t.Helper()
	inv := &mockInvoices{invoices: []domain.Invoice{pendingInvoice()}}
	if applier != nil {
		applier.inv = inv
	}
	charger := &recordingCharger{}
	pms := &fakePaymentSetups{ready: true, stripeCustomerID: "cus_stripe_1"}
	var credits CreditCollector
	if applier != nil {
		credits = applier
	}
	engine := wireBaseTax(NewEngine(&mockSubs{cycleUpdated: make(map[string]bool)}, &mockUsage{}, &mockPricing{}, inv, credits, &mockSettings{}, pms, charger, billingTestClock()))
	return inv, charger, engine
}

// TestCollectQueuedInvoices_FullyCreditCovered_MarksPaidWithoutCharge: when credits cover
// a usage invoice's whole amount due, it settles from the balance — paid,
// flag cleared, no card charge at all.
func TestCollectQueuedInvoices_FullyCreditCovered_MarksPaidWithoutCharge(t *testing.T) {
	applier := &fakeCreditApplier{applyCents: 1000}
	inv, charger, engine := retryHarness(t, applier)
	inv.invoices[0].BillingReason = domain.BillingReasonSubscriptionCycle

	charged, errs := engine.CollectQueuedInvoices(postgres.WithLivemode(context.Background(), true), 50, nil)
	if len(errs) != 0 {
		t.Fatalf("errors: %v", errs)
	}
	if charged != 1 {
		t.Fatalf("charged (settled) count: got %d, want 1", charged)
	}
	if len(charger.got) != 0 {
		t.Fatalf("card must not be charged on a fully-credited invoice; got %d charges", len(charger.got))
	}
	row := inv.invoices[0]
	if row.Status != domain.InvoicePaid || row.PaymentStatus != domain.PaymentSucceeded {
		t.Errorf("invoice state: got %s/%s, want paid/succeeded", row.Status, row.PaymentStatus)
	}
	if row.AutoChargePending {
		t.Error("AutoChargePending must be cleared after credit settlement")
	}
}

// TestCollectQueuedInvoices_CreditApplyFailure_LeavesItQueued: a failed credit
// application on a usage invoice leaves the flag set for the next tick, and
// is a skip, not an error.
func TestCollectQueuedInvoices_CreditApplyFailure_LeavesItQueued(t *testing.T) {
	applier := &fakeCreditApplier{err: errors.New("db blip")}
	inv, charger, engine := retryHarness(t, applier)
	inv.invoices[0].BillingReason = domain.BillingReasonSubscriptionCycle
	// What the store answers after the hold is released: still queued.
	inv.claimState = map[string]domain.ChargeClaimState{"inv_1": domain.ChargeClaimable}

	charged, errs := engine.CollectQueuedInvoices(postgres.WithLivemode(context.Background(), true), 50, nil)
	if len(errs) != 0 {
		t.Fatalf("a credit-apply failure is a skip, not an escalated error: %v", errs)
	}
	if charged != 0 {
		t.Fatalf("charged: got %d, want 0", charged)
	}
	if len(charger.got) != 0 {
		t.Fatalf("card must not be charged when credit apply failed; got %d charges", len(charger.got))
	}
	if !inv.invoices[0].AutoChargePending {
		t.Error("AutoChargePending must remain set so the next tick retries")
	}
}

// TestCollectQueuedInvoices_NoCreditsWired_ChargesAsBefore: nil credit applier (narrow
// test setups) preserves the legacy direct-charge behavior.
func TestCollectQueuedInvoices_NoCreditsWired_ChargesAsBefore(t *testing.T) {
	_, charger, engine := retryHarness(t, nil)

	charged, errs := engine.CollectQueuedInvoices(postgres.WithLivemode(context.Background(), true), 50, nil)
	if len(errs) != 0 || charged != 1 {
		t.Fatalf("charged/errs: got %d/%v, want 1/none", charged, errs)
	}
	if len(charger.got) != 1 || charger.got[0].AmountDueCents != 1000 {
		t.Fatalf("expected one full-amount charge, got %+v", charger.got)
	}
}

// A usage invoice that owes nothing, settled by the sweep, is paid at the
// engine's clock (fixed here), never at a zero instant.
func TestCollect_LiveZeroDueInvoiceIsPaidNow(t *testing.T) {
	inv, _, engine := retryHarness(t, nil)
	inv.invoices[0].AmountDueCents, inv.invoices[0].BillingReason = 0, domain.BillingReasonSubscriptionCycle
	charged, errs := engine.CollectQueuedInvoices(postgres.WithLivemode(context.Background(), true), 50, nil)
	if len(errs) != 0 {
		t.Fatalf("errors: %v", errs)
	}
	got := inv.invoices[0]
	want := billingTestClock().Now(context.Background())
	if got.Status != domain.InvoicePaid || got.PaidAt == nil || !got.PaidAt.Equal(want) {
		t.Fatalf("charged %d; status %s, paid_at %v; want paid at %v", charged, got.Status, got.PaidAt, want)
	}
}
