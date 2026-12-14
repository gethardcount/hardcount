package billing

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/walk"
)

// countingCharger records per-invoice charge invocations — the
// exactly-once probe for the claim tests.
type countingCharger struct {
	mu    sync.Mutex
	calls map[string]int
}

func (c *countingCharger) ChargeInvoice(_ context.Context, _ string, inv domain.Invoice, _ domain.ChargeHold, _, _ string) (domain.Invoice, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.calls == nil {
		c.calls = map[string]int{}
	}
	c.calls[inv.ID]++
	inv.PaymentStatus = domain.PaymentSucceeded
	return inv, nil
}

// TestProcessAutoCharge_DualLeaderChargesOnce reproduces the audited
// dual-leader interleaving (HA hazard #1) deterministically: BOTH
// leaders list the same candidate set (lists are claim-blind), then run
// the charge loop over it. The per-invoice CAS claim must admit exactly
// one into the charge leg — pre-fix, leader B re-charged with a
// divergent Stripe idempotency key minted from A's outcome bump.
func TestProcessAutoCharge_DualLeaderChargesOnce(t *testing.T) {
	inv := &mockInvoices{
		invoices: []domain.Invoice{{
			ID: "inv_dual", TenantID: "t1", CustomerID: "cus_1",
			Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending,
			AutoChargePending: true, AmountDueCents: 1000,
		}},
		// What the store answers B, whose claim is refused: A charged it.
		claimState: map[string]domain.ChargeClaimState{"inv_dual": domain.ChargeNothingToCharge},
	}
	pms := &fakePaymentSetups{ready: true, stripeCustomerID: "cus_stripe_1"}
	charger := &countingCharger{}
	engine := wireBaseTax(NewEngine(&mockSubs{cycleUpdated: make(map[string]bool)}, &mockUsage{}, &mockPricing{}, inv, nil, &mockSettings{}, pms, charger, billingTestClock()))

	// Both leaders fetched the candidate list BEFORE either claimed —
	// the exact premise of the hazard.
	pending, err := inv.ListAutoChargePending(context.Background(), walk.Key{}, 50)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	samePending := make([]domain.Invoice, len(pending))
	copy(samePending, pending)

	chargedA, errsA := collectEach(engine, postgres.WithLivemode(context.Background(), false), pending, nil)
	chargedB, errsB := collectEach(engine, postgres.WithLivemode(context.Background(), false), samePending, nil)

	if len(errsA) != 0 || len(errsB) != 0 {
		t.Fatalf("unexpected errors: A=%v B=%v", errsA, errsB)
	}
	if chargedA != 1 || chargedB != 0 {
		t.Errorf("charged: A=%d B=%d, want 1/0 — the claim must stop leader B before the charge leg", chargedA, chargedB)
	}
	if got := charger.calls["inv_dual"]; got != 1 {
		t.Fatalf("ChargeInvoice invocations: got %d, want exactly 1 — a second invocation is the double-charge", got)
	}
}

// failingCredits fails every credit application — drives the
// credit-apply-failure skip path.
type failingCredits struct{}

func (failingCredits) ApplyToInvoiceAt(context.Context, string, string, string, int64, time.Time, ...string) (int64, error) {
	return 0, errors.New("injected credit-apply failure")
}

// TestProcessAutoCharge_ReleasesClaimOnPreStripeSkips: the two skip
// paths where ChargeInvoice was provably never called (credit-apply
// failure, no payment method) must RELEASE the lease so the next
// tick retries immediately instead of silently waiting out five
// wall-clock minutes.
func TestProcessAutoCharge_ReleasesClaimOnPreStripeSkips(t *testing.T) {
	t.Run("no payment method", func(t *testing.T) {
		inv := &mockInvoices{
			invoices: []domain.Invoice{{
				ID: "inv_nopm", TenantID: "t1", CustomerID: "cus_1",
				Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending,
				AutoChargePending: true, AmountDueCents: 1000,
			}},
		}
		pms := &fakePaymentSetups{ready: false}
		engine := wireBaseTax(NewEngine(&mockSubs{cycleUpdated: make(map[string]bool)}, &mockUsage{}, &mockPricing{}, inv, nil, &mockSettings{}, pms, &countingCharger{}, billingTestClock()))

		pending, _ := inv.ListAutoChargePending(context.Background(), walk.Key{}, 50)
		_, _ = collectEach(engine, postgres.WithLivemode(context.Background(), false), pending, nil)

		if h, _ := inv.ClaimAutoCharge(context.Background(), "t1", "inv_nopm"); !h.Held() {
			t.Fatal("claim must be re-takeable immediately after the no-PM skip — the lease was not released")
		}
	})

	t.Run("credit apply failure", func(t *testing.T) {
		inv := &mockInvoices{
			invoices: []domain.Invoice{{
				ID: "inv_credfail", TenantID: "t1", CustomerID: "cus_1",
				Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending,
				BillingReason:     domain.BillingReasonSubscriptionCycle, // a usage invoice, the one kind credit pays
				AutoChargePending: true, AmountDueCents: 1000,
			}},
		}
		charger := &countingCharger{}
		engine := wireBaseTax(NewEngine(&mockSubs{cycleUpdated: make(map[string]bool)}, &mockUsage{}, &mockPricing{}, inv, failingCredits{}, &mockSettings{}, &fakePaymentSetups{ready: true, stripeCustomerID: "cus_s"}, charger, billingTestClock()))

		pending, _ := inv.ListAutoChargePending(context.Background(), walk.Key{}, 50)
		_, _ = collectEach(engine, postgres.WithLivemode(context.Background(), false), pending, nil)

		if charger.calls["inv_credfail"] != 0 {
			t.Fatal("charge must not fire when credit re-apply failed (overcharge guard)")
		}
		if h, _ := inv.ClaimAutoCharge(context.Background(), "t1", "inv_credfail"); !h.Held() {
			t.Fatal("claim must be re-takeable immediately after the credit-apply skip — the lease was not released")
		}
	})
}

// tokenCharger records the hold each charge was handed.
type tokenCharger struct {
	got []domain.ChargeHold
}

func (c *tokenCharger) ChargeInvoice(_ context.Context, _ string, inv domain.Invoice, hold domain.ChargeHold, _, _ string) (domain.Invoice, error) {
	c.got = append(c.got, hold)
	return inv, nil
}

// failAfterCredits fails every read of the invoice once credits were
// applied: the collector's refresh after the credit apply.
type failAfterCredits struct {
	*mockInvoices
	credits *fakeCreditApplier
}

func (f *failAfterCredits) GetInvoice(ctx context.Context, tenantID, id string) (domain.Invoice, error) {
	if f.credits.calls > 0 {
		return domain.Invoice{}, errors.New("injected refresh failure")
	}
	return f.mockInvoices.GetInvoice(ctx, tenantID, id)
}

// The collector hands the charge the hold its claim took (ADR-127: the charge
// re-checks that exact token right before sending), and releases the hold on
// every path that sends no charge — a settle that needed none, a settle that
// failed, and a refresh that failed after the credit apply — so the invoice
// does not wait for the stale-hold sweep for nothing.
func TestProcessAutoCharge_HoldTokenAndNoChargeReleases(t *testing.T) {
	t.Run("the charge gets the claim's token", func(t *testing.T) {
		inv := &mockInvoices{invoices: []domain.Invoice{{
			ID: "inv_tok", TenantID: "t1", CustomerID: "cus_1",
			Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending,
			AutoChargePending: true, AmountDueCents: 1000,
		}}}
		charger := &tokenCharger{}
		engine := wireBaseTax(NewEngine(&mockSubs{cycleUpdated: make(map[string]bool)}, &mockUsage{}, &mockPricing{}, inv, nil, &mockSettings{}, &fakePaymentSetups{ready: true, stripeCustomerID: "cus_s"}, charger, billingTestClock()))
		pending, _ := inv.ListAutoChargePending(context.Background(), walk.Key{}, 50)
		_, _ = collectEach(engine, postgres.WithLivemode(context.Background(), false), pending, nil)
		if len(charger.got) != 1 || !charger.got[0].Held() || charger.got[0] != inv.claimed["inv_tok"] {
			t.Fatalf("charge got holds %v, want exactly the token the claim took (%v)", charger.got, inv.claimed["inv_tok"])
		}
	})

	t.Run("nothing owed: settled and released", func(t *testing.T) {
		inv := &mockInvoices{invoices: []domain.Invoice{{
			ID: "inv_zero", TenantID: "t1", CustomerID: "cus_1",
			Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending,
			AutoChargePending: true, AmountDueCents: 0,
		}}}
		charger := &countingCharger{}
		engine := wireBaseTax(NewEngine(&mockSubs{cycleUpdated: make(map[string]bool)}, &mockUsage{}, &mockPricing{}, inv, nil, &mockSettings{}, &fakePaymentSetups{ready: true, stripeCustomerID: "cus_s"}, charger, billingTestClock()))
		pending, _ := inv.ListAutoChargePending(context.Background(), walk.Key{}, 50)
		_, _ = collectEach(engine, postgres.WithLivemode(context.Background(), false), pending, nil)
		if charger.calls["inv_zero"] != 0 {
			t.Fatal("charged an invoice with nothing owed")
		}
		if inv.holdSet("inv_zero") {
			t.Fatal("the hold is still set after a settle that sent no charge")
		}
	})

	t.Run("nothing owed, the settle fails: the error returned, released, still queued", func(t *testing.T) {
		blip := errors.New("db blip")
		inv := &mockInvoices{markPaidErr: blip, invoices: []domain.Invoice{{
			ID: "inv_zero", TenantID: "t1", CustomerID: "cus_1",
			Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending,
			AutoChargePending: true, AmountDueCents: 0,
		}}}
		engine := wireBaseTax(NewEngine(&mockSubs{cycleUpdated: make(map[string]bool)}, &mockUsage{}, &mockPricing{}, inv, nil, &mockSettings{}, &fakePaymentSetups{ready: true, stripeCustomerID: "cus_s"}, &countingCharger{}, billingTestClock()))
		pending, _ := inv.ListAutoChargePending(context.Background(), walk.Key{}, 50)
		settled, errs := collectEach(engine, postgres.WithLivemode(context.Background(), false), pending, nil)
		if settled != 0 || len(errs) != 1 || !errors.Is(errs[0], blip) {
			t.Fatalf("settled %d, errors %v; want 0 and the MarkPaid error", settled, errs)
		}
		if inv.holdSet("inv_zero") {
			t.Fatal("the hold is still set after a settle that failed")
		}
		if !inv.invoices[0].AutoChargePending {
			t.Fatal("the invoice left the queue; a later run must settle it")
		}
	})

	t.Run("refresh after the credit apply fails: released", func(t *testing.T) {
		base := &mockInvoices{invoices: []domain.Invoice{{
			ID: "inv_refresh", TenantID: "t1", CustomerID: "cus_1",
			Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending,
			BillingReason:     domain.BillingReasonSubscriptionCycle, // a usage invoice, the one kind credit pays
			AutoChargePending: true, AmountDueCents: 1000,
		}}}
		credits := &fakeCreditApplier{inv: base, applyCents: 100}
		inv := &failAfterCredits{mockInvoices: base, credits: credits}
		charger := &countingCharger{}
		engine := wireBaseTax(NewEngine(&mockSubs{cycleUpdated: make(map[string]bool)}, &mockUsage{}, &mockPricing{}, inv, credits, &mockSettings{}, &fakePaymentSetups{ready: true, stripeCustomerID: "cus_s"}, charger, billingTestClock()))
		pending, _ := base.ListAutoChargePending(context.Background(), walk.Key{}, 50)
		_, _ = collectEach(engine, postgres.WithLivemode(context.Background(), false), pending, nil)
		if charger.calls["inv_refresh"] != 0 {
			t.Fatal("charged after a failed refresh")
		}
		if base.holdSet("inv_refresh") {
			t.Fatal("the hold is still set after a refresh failure that sent no charge")
		}
	})
}
