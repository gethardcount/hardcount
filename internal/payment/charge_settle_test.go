package payment

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

func finalizedPendingInvoice() domain.Invoice {
	issued := time.Date(2024, 5, 1, 0, 0, 0, 0, time.UTC)
	return domain.Invoice{
		ID: "inv_1", TenantID: "t1", CustomerID: "cus_1",
		Status:             domain.InvoiceFinalized,
		PaymentStatus:      domain.PaymentPending,
		AmountDueCents:     5000,
		TotalAmountCents:   5000,
		Currency:           "USD",
		IssuedAt:           &issued,
		BillingPeriodStart: issued.Add(-30 * 24 * time.Hour),
		BillingPeriodEnd:   issued,
	}
}

// TestChargeInvoice_SyncSuccessSettlesInline locks ADR-049 Phase 3: when Stripe
// returns a `succeeded` PaymentIntent synchronously in the create response (the
// common off-session card case), the charge path settles the invoice INLINE —
// no webhook required, so the invoice settles in-request rather than waiting
// on the webhook.
func TestChargeInvoice_SyncSuccessSettlesInline(t *testing.T) {
	client := &mockStripeClient{piID: "pi_ok", chargeStatus: "succeeded"}
	invoices := newMockInvoiceUpdater()
	invoices.invoices["inv_1"] = finalizedPendingInvoice()
	s := NewStripe(client, invoices, newMockWebhookStore(), nil)

	got, err := s.ChargeInvoice(postgres.WithLivemode(context.Background(), true), "t1", invoices.invoices["inv_1"], testHold, "cus_stripe_abc", "pm_test")
	if err != nil {
		t.Fatalf("ChargeInvoice: %v", err)
	}
	// Returned invoice reflects the settled state (callers act on it).
	if got.PaymentStatus != domain.PaymentSucceeded || got.Status != domain.InvoicePaid {
		t.Errorf("returned invoice: got payment=%q status=%q, want succeeded/paid", got.PaymentStatus, got.Status)
	}
	// Persisted state is settled WITHOUT any webhook.
	stored := invoices.invoices["inv_1"]
	if stored.PaymentStatus != domain.PaymentSucceeded || stored.Status != domain.InvoicePaid {
		t.Errorf("stored invoice: got payment=%q status=%q, want succeeded/paid (settled inline, no webhook)", stored.PaymentStatus, stored.Status)
	}
	if stored.PaidAt == nil {
		t.Error("paid_at must be set by the inline settle")
	}
	if stored.StripePaymentIntentID != "pi_ok" {
		t.Errorf("stripe_payment_intent_id: got %q, want pi_ok", stored.StripePaymentIntentID)
	}
}

// answersLater is Stripe answering a minute after it was asked, on the
// server's clock.
type answersLater struct {
	*mockStripeClient
	server *clock.Fake
}

func (a answersLater) CreateUnconfirmedPaymentIntent(ctx context.Context, p PaymentIntentParams) (PaymentIntentResult, error) {
	a.server.Advance(time.Minute)
	return a.mockStripeClient.CreateUnconfirmedPaymentIntent(ctx, p)
}

// A charge's result is its own event: it is recorded when it arrives, not at
// the instant the charge's action carries. An inline success
// is paid then; a decline is recorded failed then; a refusal with no
// PaymentIntent is stamped failed then; a payment Stripe is still processing
// is stamped processing then; a refusal below Stripe's minimum is stamped
// then.
func TestChargeInvoice_AnInlineResultIsRecordedWhenItArrives(t *testing.T) {
	action := time.Date(2026, 11, 16, 23, 59, 58, 0, time.UTC)
	arrived := action.Add(time.Minute)
	for _, c := range []struct {
		name         string
		client       *mockStripeClient
		paid         bool
		declined     bool
		stamped      domain.InvoicePaymentStatus // the stamp's status; updated_at is its time
		belowMinimum bool
	}{
		{name: "a success", client: &mockStripeClient{piID: "pi_ok", chargeStatus: "succeeded"}, paid: true},
		{name: "a decline", client: &mockStripeClient{shouldFail: true}, declined: true},
		{name: "a refusal with no PaymentIntent", client: &mockStripeClient{shouldFail: true, failErr: &PaymentError{Message: "invalid payment method"}}, stamped: domain.PaymentFailed},
		{name: "a payment still processing", client: &mockStripeClient{piID: "pi_async", chargeStatus: "processing"}, stamped: domain.PaymentProcessing},
		{name: "a refusal below Stripe's minimum", client: &mockStripeClient{shouldFail: true, failErr: &BelowMinimumError{Message: "Amount must be at least $0.50 usd"}}, belowMinimum: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			invoices := &stampTimeUpdater{mockInvoiceUpdater: newMockInvoiceUpdater()}
			invoices.invoices["inv_1"] = finalizedPendingInvoice()
			server := clock.NewFake(action)
			s := NewStripe(answersLater{c.client, server}, invoices, newMockWebhookStore(), nil)
			s.SetClock(server)

			ctx := clock.WithEffectiveNow(postgres.WithLivemode(context.Background(), true), action)
			_, _ = s.ChargeInvoice(ctx, "t1", invoices.invoices["inv_1"], testHold, "cus_stripe_abc", "pm_test")
			if c.paid {
				if paid := invoices.invoices["inv_1"].PaidAt; paid == nil || !paid.Equal(arrived) {
					t.Errorf("paid_at %v, want %v, when Stripe's answer arrived", paid, arrived)
				}
				return
			}
			if c.belowMinimum {
				if at := invoices.invoices["inv_1"].BelowMinimumAt; at == nil || !at.Equal(arrived) {
					t.Errorf("below_minimum_at %v, want %v, when Stripe's answer arrived", at, arrived)
				}
				return
			}
			if c.declined {
				if !invoices.failedAt.Equal(arrived) {
					t.Errorf("failed stamp at %v, want %v, when Stripe's answer arrived", invoices.failedAt, arrived)
				}
				return
			}
			if stored := invoices.invoices["inv_1"]; stored.PaymentStatus != c.stamped || !stored.UpdatedAt.Equal(arrived) {
				t.Errorf("invoice %s updated at %v, want %s at %v, when Stripe's answer arrived", stored.PaymentStatus, stored.UpdatedAt, c.stamped, arrived)
			}
		})
	}
}

// TestChargeInvoice_ProcessingStaysProcessing confirms a genuinely in-flight
// status (async methods / a PI Stripe returned non-terminal) is NOT settled
// inline — it stays `processing` and awaits the webhook (+ the reconciler
// backstop from Phase 2).
func TestChargeInvoice_ProcessingStaysProcessing(t *testing.T) {
	client := &mockStripeClient{piID: "pi_async", chargeStatus: "processing"}
	invoices := newMockInvoiceUpdater()
	invoices.invoices["inv_1"] = finalizedPendingInvoice()
	s := NewStripe(client, invoices, newMockWebhookStore(), nil)

	got, err := s.ChargeInvoice(postgres.WithLivemode(context.Background(), true), "t1", invoices.invoices["inv_1"], testHold, "cus_stripe_abc", "pm_test")
	if err != nil {
		t.Fatalf("ChargeInvoice: %v", err)
	}
	if got.PaymentStatus != domain.PaymentProcessing {
		t.Errorf("returned invoice: got %q, want processing", got.PaymentStatus)
	}
	stored := invoices.invoices["inv_1"]
	if stored.PaymentStatus != domain.PaymentProcessing {
		t.Errorf("stored invoice: got %q, want processing (in-flight awaits webhook)", stored.PaymentStatus)
	}
	if stored.Status == domain.InvoicePaid {
		t.Error("an in-flight charge must NOT mark the invoice paid")
	}
	if stored.StripePaymentIntentID != "pi_async" {
		t.Errorf("stripe_payment_intent_id: got %q, want pi_async", stored.StripePaymentIntentID)
	}
}

// TestChargeAttemptFacts_RecordedAtChokepoint locks the ADR-102/103
// writer split: the CHOKEPOINT records the attempt when it asks Stripe
// for money — a definite decline is a failed fact even with no webhook yet,
// and a synchronous success is inserted `pending` before the settle resolves
// it. The OUTCOME half now lands inside the
// settle transaction (store-side, ADR-103), so it is proven by
// TestChargeAttempt_SettleTransitionsResolveOutcomeAtomically rather
// than by a post-commit write here.
func TestChargeAttemptFacts_RecordedAtChokepoint(t *testing.T) {
	// Declined charge → one failed attempt fact with the provider reason.
	client := &mockStripeClient{shouldFail: true, failErr: &PaymentError{
		Message: "Your card was declined.", DeclineCode: "card_declined", PaymentIntentID: "pi_declined",
	}}
	invoices := newMockInvoiceUpdater()
	invoices.invoices["inv_1"] = finalizedPendingInvoice()
	s := NewStripe(client, invoices, newMockWebhookStore(), nil)
	if _, err := s.ChargeInvoice(postgres.WithLivemode(context.Background(), true), "t1", invoices.invoices["inv_1"], testHold, "cus_stripe_abc", "pm_test"); err == nil {
		t.Fatal("declined charge must return an error")
	}
	if len(invoices.chargeAttempts) != 1 {
		t.Fatalf("declined charge: %d attempt facts, want 1", len(invoices.chargeAttempts))
	}
	a := invoices.chargeAttempts[0]
	if a.Outcome != domain.ChargeAttemptFailed || a.Trigger != domain.ChargeTriggerAutoCharge ||
		a.StripePaymentIntentID != "pi_declined" || a.ProviderReason != "Your card was declined." {
		t.Fatalf("declined attempt fact wrong: %+v", a)
	}

	// Synchronous success → the chokepoint's pending insert carries the
	// trigger + PI; the settle tx flips it to succeeded.
	client = &mockStripeClient{piID: "pi_ok", chargeStatus: "succeeded"}
	invoices = newMockInvoiceUpdater()
	invoices.invoices["inv_1"] = finalizedPendingInvoice()
	s = NewStripe(client, invoices, newMockWebhookStore(), nil)
	if _, err := s.ChargeInvoice(postgres.WithLivemode(context.Background(), true), "t1", invoices.invoices["inv_1"], testHold, "cus_stripe_abc", "pm_test"); err != nil {
		t.Fatalf("ChargeInvoice: %v", err)
	}
	if len(invoices.chargeAttempts) != 1 {
		t.Fatalf("sync success: %d chokepoint writes, want 1 (pending insert)", len(invoices.chargeAttempts))
	}
	if invoices.chargeAttempts[0].Outcome != domain.ChargeAttemptPending ||
		invoices.chargeAttempts[0].StripePaymentIntentID != "pi_ok" {
		t.Fatalf("sync success insert wrong: %+v", invoices.chargeAttempts[0])
	}
}

// TestChargeHold_ReleasedOnDefinitiveOutcomes: the charge frees the
// invoice's charge hold when Stripe declines the confirm: the call is over,
// and keeping the hold would only block the next charge, such as the
// operator's Collect payment. An inline settle needs no release: its paid
// write frees the hold (TestSettle_FreesTheChargeHoldOfTheAttemptItEnds). An
// unclear confirm or a processing payment keeps the hold: the charge may
// still be taking money at Stripe, and until the hold ends the unknown sweep
// leaves its PaymentIntent alone and a void or an offline payment is refused.
func TestChargeHold_ReleasedOnDefinitiveOutcomes(t *testing.T) {
	charge := func(client *mockStripeClient) *mockInvoiceUpdater {
		t.Helper()
		invoices := newMockInvoiceUpdater()
		invoices.invoices["inv_1"] = finalizedPendingInvoice()
		s := NewStripe(client, invoices, newMockWebhookStore(), nil)
		_, _ = s.ChargeInvoice(postgres.WithLivemode(context.Background(), true), "t1", invoices.invoices["inv_1"], testHold, "cus_stripe_abc", "pm_test")
		return invoices
	}

	// Definite decline → released.
	inv := charge(&mockStripeClient{shouldFail: true, failErr: &PaymentError{
		Message: "Your card was declined.", DeclineCode: "card_declined", PaymentIntentID: "pi_x",
	}})
	if len(inv.holdReleases) != 1 {
		t.Fatalf("definite decline: %d hold releases, want 1", len(inv.holdReleases))
	}

	// Inline settle success → no separate release.
	inv = charge(&mockStripeClient{piID: "pi_ok", chargeStatus: "succeeded"})
	if len(inv.holdReleases) != 0 {
		t.Fatalf("inline settle: %d hold releases, want 0 (the paid write frees the hold)", len(inv.holdReleases))
	}

	// Unclear confirm → the hold stays, for the unknown sweep.
	inv = charge(&mockStripeClient{shouldFail: true, failErr: &PaymentError{
		Message: "connection reset", Unknown: true,
	}})
	if len(inv.holdReleases) != 0 {
		t.Fatalf("unclear confirm: %d hold releases, want 0 (the hold must stay until it ends)", len(inv.holdReleases))
	}

	// Processing → the hold stays (the charge is in flight).
	inv = charge(&mockStripeClient{piID: "pi_async", chargeStatus: "processing"})
	if len(inv.holdReleases) != 0 {
		t.Fatalf("processing: %d hold releases, want 0", len(inv.holdReleases))
	}
}

// TestChargeInvoice_RefusesWrittenOff_BeforeStripe: the ADR-113 belt gate.
//
// Every claim refuses uncollectible (an invoice written off before
// write-offs were removed); chargeInvoice refuses one that reaches it
// anyway. Until 2026-08-06 it admitted one and would have minted a real
// PaymentIntent against a written-off debt. The assertion on client.calls is
// the load-bearing half: the refusal must happen BEFORE any Stripe call.
//
// Both arms in one test: the finalized invoice must still reach Stripe — or
// the gate would have silently disabled charging.
func TestChargeInvoice_RefusesWrittenOff_BeforeStripe(t *testing.T) {
	t.Run("written-off invoice is refused before Stripe", func(t *testing.T) {
		inv := finalizedPendingInvoice()
		inv.Status = domain.InvoiceUncollectible

		client := &mockStripeClient{piID: "pi_declined", shouldFail: true}
		invoices := newMockInvoiceUpdater()
		invoices.invoices["inv_1"] = inv
		s := NewStripe(client, invoices, newMockWebhookStore(), nil)

		_, err := s.ChargeInvoice(postgres.WithLivemode(context.Background(), true), "t1", inv, testHold, "cus_stripe_abc", "pm_test")
		if err == nil {
			t.Fatal("ChargeInvoice accepted a WRITTEN-OFF invoice — ADR-113: nothing initiates money against one")
		}
		if client.createCalls != 0 {
			t.Errorf("the refusal must fire BEFORE Stripe: %d PaymentIntent create call(s) were made against a written-off invoice", client.createCalls)
		}
	})

	t.Run("finalized invoice still reaches Stripe", func(t *testing.T) {
		inv := finalizedPendingInvoice()
		client := &mockStripeClient{piID: "pi_declined", shouldFail: true}
		invoices := newMockInvoiceUpdater()
		invoices.invoices["inv_1"] = inv
		s := NewStripe(client, invoices, newMockWebhookStore(), nil)

		_, _ = s.ChargeInvoice(postgres.WithLivemode(context.Background(), true), "t1", inv, testHold, "cus_stripe_abc", "pm_test")

		if client.createCalls != 1 {
			t.Errorf("regression: %d PaymentIntent create calls for a finalized invoice, want 1 — the guard is too wide", client.createCalls)
		}
	})
}
