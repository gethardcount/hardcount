package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/payment"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// erroringPaymentSetups returns a resolve ERROR — the "can't determine PM
// state" case, distinct from a clean "no PM on file".
type erroringPaymentSetups struct{ err error }

func (f *erroringPaymentSetups) ResolveForCharge(_ context.Context, _, _ string) (string, string, error) {
	return "", "", f.err
}

// collectFixture builds an engine around one finalized $50 invoice, queued for
// collection the way the store writes it at finalize. paymentSetups/charger
// default to wireBaseTax's no-PM/sentinel pair; tests override per arm.
func collectFixture() (*Engine, *mockInvoices, *fakeInvoiceEmailer, domain.Invoice) {
	inv := domain.Invoice{
		ID: "inv_c1", TenantID: "t1", CustomerID: "cus_1",
		Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending,
		TaxFacts:      domain.TaxFacts{TaxStatus: domain.InvoiceTaxOK},
		SubtotalCents: 5000, TotalAmountCents: 5000, AmountDueCents: 5000,
		AutoChargePending: true,
	}
	invoices := &mockInvoices{invoices: []domain.Invoice{inv}}
	e := wireBaseTax(NewEngine(&mockSubs{}, &mockUsage{}, &mockPricing{}, invoices, nil, &mockSettings{}, nil, nil, billingTestClock()))
	emailer := e.invoiceEmailer.(*fakeInvoiceEmailer)
	return e, invoices, emailer, inv
}

// usageCollectFixture is collectFixture with a usage invoice, the one kind
// credit pays.
func usageCollectFixture() (*Engine, *mockInvoices, *fakeInvoiceEmailer, domain.Invoice) {
	e, invoices, emailer, inv := collectFixture()
	inv.BillingReason = domain.BillingReasonSubscriptionCycle
	invoices.invoices[0] = inv
	return e, invoices, emailer, inv
}

func autoChargePending(t *testing.T, invoices *mockInvoices, id string) bool {
	t.Helper()
	for _, iv := range invoices.invoices {
		if iv.ID == id {
			return iv.AutoChargePending
		}
	}
	t.Fatalf("invoice %s not in mock", id)
	return false
}

// anchorCreditApplier records the instant credits were applied at.
type anchorCreditApplier struct {
	inv *mockInvoices
	at  []time.Time
}

func (f *anchorCreditApplier) ApplyToInvoiceAt(_ context.Context, _, _, _ string, _ int64, at time.Time, _ ...string) (int64, error) {
	f.at = append(f.at, at)
	return 0, nil
}

// CollectFromCredit runs collectorOver with f as its credit applier.
func (f *anchorCreditApplier) CollectFromCredit(ctx context.Context, tenantID, id string, at time.Time) (domain.Invoice, error) {
	return collectorOver{inv: f.inv, credits: f}.CollectFromCredit(ctx, tenantID, id, at)
}

// TestCollectInvoice pins the finalize-time nudge: it runs the sweep's own
// collector on one invoice, so every arm below is the sweep's behavior, and a
// failure leaves the invoice queued for the sweep rather than lost.
func TestCollectInvoice(t *testing.T) {
	ctx := postgres.WithLivemode(context.Background(), false) // the collector reads the mode for the Stripe connection

	t.Run("PM ready → charged once, flag cleared, no email", func(t *testing.T) {
		e, invoices, emailer, inv := collectFixture()
		e.paymentSetups = &fakePaymentSetups{ready: true, stripeCustomerID: "cus_stripe"}
		charger := &recordingCharger{store: invoices}
		e.charger = charger

		e.CollectInvoice(ctx, "t1", inv.ID, nil)
		if len(charger.got) != 1 {
			t.Fatalf("charges = %d, want 1", len(charger.got))
		}
		if autoChargePending(t, invoices, inv.ID) {
			t.Error("a successful charge must clear the queue flag")
		}
		if len(emailer.sent) != 0 {
			t.Errorf("PM-ready path must not email, got %d", len(emailer.sent))
		}
	})

	t.Run("no PM → the invoice email, stays queued", func(t *testing.T) {
		e, invoices, emailer, inv := collectFixture()

		e.CollectInvoice(ctx, "t1", inv.ID, nil)
		if len(emailer.sent) != 1 {
			t.Fatalf("invoice emails = %v, want one", emailer.sent)
		}
		if !autoChargePending(t, invoices, inv.ID) {
			t.Error("a card-less invoice must stay queued so attaching a card collects it")
		}
		got, _ := invoices.GetInvoice(ctx, "t1", inv.ID)
		if got.InvoiceEmailedAt == nil {
			t.Error("send-once marker must be stamped")
		}
	})

	t.Run("then the sweep stays silent: one email across nudge + sweep", func(t *testing.T) {
		e, _, emailer, inv := collectFixture()

		e.CollectInvoice(ctx, "t1", inv.ID, nil)
		// The sweep lists the same row; hand it the PRE-email snapshot to
		// prove the collector re-reads after claiming instead of trusting it.
		if _, err := e.collectOne(ctx, inv, nil); err != nil {
			t.Fatalf("sweep err: %v", err)
		}
		if len(emailer.sent) != 1 {
			t.Errorf("emails = %v, want exactly 1", emailer.sent)
		}
	})

	t.Run("PM resolve ERROR → no email (unknown ≠ missing), stays queued", func(t *testing.T) {
		e, invoices, emailer, inv := collectFixture()
		e.paymentSetups = &erroringPaymentSetups{err: errors.New("db blip")}

		e.CollectInvoice(ctx, "t1", inv.ID, nil)
		if len(emailer.sent) != 0 {
			t.Errorf("resolver error must NOT email the customer, got %d", len(emailer.sent))
		}
		if !autoChargePending(t, invoices, inv.ID) {
			t.Error("must stay queued for the sweep")
		}
		if invoices.holdSet(inv.ID) {
			t.Error("the charge hold must be released")
		}
	})

	t.Run("reload fails → nothing charged, stays queued for the sweep", func(t *testing.T) {
		e, invoices, _, inv := collectFixture()
		e.paymentSetups = &fakePaymentSetups{ready: true, stripeCustomerID: "cus_stripe"}
		charger := &recordingCharger{}
		e.charger = charger
		invoices.getErr = errors.New("reload blip")

		e.CollectInvoice(ctx, "t1", inv.ID, nil)
		invoices.getErr = nil
		if len(charger.got) != 0 {
			t.Errorf("no charge on a failed reload, got %d", len(charger.got))
		}
		if !autoChargePending(t, invoices, inv.ID) {
			t.Error("the queue flag is the recovery; it must survive")
		}
	})

	t.Run("decline → flag cleared: the sweep never charges it again", func(t *testing.T) {
		e, invoices, _, inv := collectFixture()
		e.paymentSetups = &fakePaymentSetups{ready: true, stripeCustomerID: "cus_stripe"}
		e.charger = &fakeChargerDecline{store: invoices}

		e.CollectInvoice(ctx, "t1", inv.ID, nil)
		if autoChargePending(t, invoices, inv.ID) {
			t.Error("a decline leaves the queue: the sweep must not charge the refused card again")
		}
	})

	t.Run("draft → not collected", func(t *testing.T) {
		// A usage draft, so the credit check below could fail.
		e, invoices, notifier, inv := usageCollectFixture()
		invoices.invoices[0].Status = domain.InvoiceDraft
		invoices.invoices[0].TaxStatus = domain.InvoiceTaxPending
		charger := &recordingCharger{}
		e.charger = charger
		e.paymentSetups = &fakePaymentSetups{ready: true, stripeCustomerID: "cus_stripe"}
		applier := &fakeCreditApplier{inv: invoices, applyCents: 5000}
		e.credits = applier

		e.CollectInvoice(ctx, "t1", inv.ID, nil)
		if len(charger.got) != 0 || len(notifier.sent) != 0 || applier.calls != 0 {
			t.Errorf("a draft must not be charged, emailed, or have credits applied (charges=%d emails=%d credit applies=%d)",
				len(charger.got), len(notifier.sent), applier.calls)
		}
	})

	t.Run("survives caller cancellation; charge keeps its deadline", func(t *testing.T) {
		e, _, _, inv := collectFixture()
		e.paymentSetups = &fakePaymentSetups{ready: true, stripeCustomerID: "cus_stripe"}
		charger := &ctxProbeCharger{}
		e.charger = charger

		callerCtx, cancel := context.WithCancel(postgres.WithLivemode(context.Background(), false))
		cancel() // the HTTP client is already gone

		e.CollectInvoice(callerCtx, "t1", inv.ID, nil)
		if !charger.called {
			t.Fatal("nothing was charged: the collect read the invoice on the caller's ended context, before its detach")
		}
		if charger.ctxErrAtCall != nil {
			t.Errorf("charge ctx must be detached from the caller's cancellation, got err=%v", charger.ctxErrAtCall)
		}
		if !charger.hadDeadline {
			t.Error("charge ctx must still carry the 30s deadline after the detach")
		}
	})

	t.Run("credits apply at the caller's anchor (cycle boundary), not now", func(t *testing.T) {
		e, invoices, _, inv := usageCollectFixture()
		applier := &anchorCreditApplier{inv: invoices}
		e.credits = applier
		boundary := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)

		e.CollectInvoice(ctx, "t1", inv.ID, &boundary)
		if len(applier.at) != 1 || !applier.at[0].Equal(boundary) {
			t.Errorf("credit apply at = %v, want the period boundary %v", applier.at, boundary)
		}
	})
}

// TestCollect_Credits pins ADR-088, as amended on 2026-12-09, on the one
// collector: an invoice the operator makes gets no credit and is charged the
// whole amount; a usage invoice that credit covers settles paid with no
// charge; and an apply failure leaves a usage invoice queued (trap R1).
func TestCollect_Credits(t *testing.T) {
	ctx := postgres.WithLivemode(context.Background(), false)

	t.Run("an invoice the operator makes → no credit, card charged the whole amount", func(t *testing.T) {
		e, invoices, _, inv := collectFixture()
		e.paymentSetups = &fakePaymentSetups{ready: true, stripeCustomerID: "cus_stripe"}
		charger := &recordingCharger{}
		e.charger = charger
		applier := &fakeCreditApplier{inv: invoices, applyCents: 2000}
		e.credits = applier

		e.CollectInvoice(ctx, "t1", inv.ID, nil)
		if applier.calls != 0 || len(charger.got) != 1 || charger.got[0].AmountDueCents != 5000 {
			t.Fatalf("credit applies %d, charges %v; want no credit and one charge of 5000", applier.calls, charger.got)
		}
	})

	t.Run("a usage invoice credit covers → settled paid, no charge", func(t *testing.T) {
		e, invoices, notifier, inv := usageCollectFixture()
		e.paymentSetups = &fakePaymentSetups{ready: true, stripeCustomerID: "cus_stripe"}
		charger := &recordingCharger{}
		e.charger = charger
		e.credits = &fakeCreditApplier{inv: invoices, applyCents: 5000}

		e.CollectInvoice(ctx, "t1", inv.ID, nil)
		if len(charger.got) != 0 {
			t.Errorf("fully covered → no charge, got %d", len(charger.got))
		}
		got, _ := invoices.GetInvoice(ctx, "t1", inv.ID)
		if got.Status != domain.InvoicePaid || got.AutoChargePending {
			t.Errorf("invoice = %s pending=%v, want paid and dequeued", got.Status, got.AutoChargePending)
		}
		if len(notifier.sent) != 0 {
			t.Errorf("no email on a settled invoice, got %d", len(notifier.sent))
		}
	})

	// The only refusal of the settle that is not an error: another writer
	// paid the invoice first, and owns its effects.
	t.Run("a usage invoice another writer pays under the collect → not collected, no error, no email", func(t *testing.T) {
		e, invoices, notifier, inv := usageCollectFixture()
		e.paymentSetups = &fakePaymentSetups{ready: true, stripeCustomerID: "cus_stripe"}
		charger := &recordingCharger{}
		e.charger = charger
		applier := &fakeCreditApplier{inv: invoices, applyCents: 5000, paidByAnother: true}
		e.credits = applier

		settled, errs := collectEach(e, ctx, []domain.Invoice{inv}, nil)
		if settled != 0 || len(errs) != 0 {
			t.Fatalf("settled %d, errors %v; want 0 and none", settled, errs)
		}
		if applier.calls != 1 || len(charger.got) != 0 || len(notifier.sent) != 0 {
			t.Errorf("credit draws %d, charges %d, emails %d; want 1, 0, 0", applier.calls, len(charger.got), len(notifier.sent))
		}
	})

	// A failure after the credit apply, here the settle's, is not a failed
	// apply: the run counts it, and the hold is released.
	t.Run("a usage invoice credit covers, the settle fails → the run counts the error, released", func(t *testing.T) {
		e, invoices, _, inv := usageCollectFixture()
		e.paymentSetups = &fakePaymentSetups{ready: true, stripeCustomerID: "cus_stripe"}
		blip := errors.New("outbox blip")
		invoices.settleErr = blip
		invoices.claimState = map[string]domain.ChargeClaimState{inv.ID: domain.ChargeClaimable} // a later run could take it
		e.credits = &fakeCreditApplier{inv: invoices, applyCents: 5000}

		settled, errs := collectEach(e, ctx, []domain.Invoice{inv}, nil)
		if settled != 0 || len(errs) != 1 || !errors.Is(errs[0], blip) || errors.Is(errs[0], domain.ErrLeftForNextRun) {
			t.Fatalf("settled %d, errors %v; want 0 and the settle's error, not left for the next run", settled, errs)
		}
		if invoices.holdSet(inv.ID) {
			t.Fatal("the hold is still set after a failed settle that sent no charge")
		}
	})

	t.Run("a usage invoice whose apply FAILS → nothing charged, stays queued (R1)", func(t *testing.T) {
		e, invoices, _, inv := usageCollectFixture()
		e.paymentSetups = &fakePaymentSetups{ready: true, stripeCustomerID: "cus_stripe"}
		charger := &recordingCharger{}
		e.charger = charger
		e.credits = &fakeCreditApplier{inv: invoices, err: errors.New("ledger blip")}

		e.CollectInvoice(ctx, "t1", inv.ID, nil)
		if len(charger.got) != 0 {
			t.Fatalf("apply failure must NEVER charge the pre-credit amount, got %d charges", len(charger.got))
		}
		if !autoChargePending(t, invoices, inv.ID) {
			t.Error("apply failure must leave the invoice queued (the sweep re-applies)")
		}
	})
}

// A usage invoice that credit does not cover is emailed once. A second
// collect that starts while the first is sending (the collect after a
// finalize and the sweep) finds the invoice held and sends nothing: the email
// goes out before the hold is released.
func TestCollect_UsageInvoiceEmailedOnceUnderTheHold(t *testing.T) {
	ctx := postgres.WithLivemode(context.Background(), false)
	e, invoices, emailer, inv := usageCollectFixture()
	e.credits = &fakeCreditApplier{inv: invoices, applyCents: 1000}
	invoices.claimState = map[string]domain.ChargeClaimState{inv.ID: domain.ChargeHeldByAttempt}
	emailer.during = func() { e.CollectInvoice(ctx, "t1", inv.ID, nil) }

	e.CollectInvoice(ctx, "t1", inv.ID, nil)
	if len(emailer.sent) != 1 {
		t.Fatalf("invoice emails %v, want one", emailer.sent)
	}
	if invoices.holdSet(inv.ID) || !autoChargePending(t, invoices, inv.ID) {
		t.Fatal("want the hold released and the invoice still queued")
	}
}

// TestCollect_ZeroDueSettles: an invoice owing nothing — born $0, or
// brought to $0 by credits — is settled paid by the collector with no
// charge. Pre-fix every collection path required amount_due > 0, so these sat
// finalized and "awaiting payment" forever.
func TestCollect_ZeroDueSettles(t *testing.T) {
	ctx := postgres.WithLivemode(context.Background(), false)
	e, invoices, notifier, inv := collectFixture()
	invoices.invoices[0].AmountDueCents = 0 // e.g. credits covered it
	e.paymentSetups = &fakePaymentSetups{ready: true, stripeCustomerID: "cus_stripe"}
	charger := &recordingCharger{}
	e.charger = charger

	if settled, err := e.collectOne(ctx, inv, nil); !settled || err != nil {
		t.Fatalf("settled=%v err=%v, want settled", settled, err)
	}
	got, _ := invoices.GetInvoice(ctx, "t1", inv.ID)
	if got.Status != domain.InvoicePaid {
		t.Errorf("status = %s, want paid", got.Status)
	}
	if len(charger.got) != 0 || len(notifier.sent) != 0 {
		t.Errorf("a $0 invoice is neither charged nor emailed (charges=%d emails=%d)", len(charger.got), len(notifier.sent))
	}
}

// ctxProbeCharger records ctx liveness + deadline at charge time.
type ctxProbeCharger struct {
	called       bool
	ctxErrAtCall error
	hadDeadline  bool
}

func (c *ctxProbeCharger) ChargeInvoice(ctx context.Context, _ string, inv domain.Invoice, _ domain.ChargeHold, _, _ string) (domain.Invoice, error) {
	c.called = true
	c.ctxErrAtCall = ctx.Err()
	_, c.hadDeadline = ctx.Deadline()
	return inv, nil
}

// A catch-up cycle close (several periods closed in one run, as a late tick
// does) collects each invoice at ITS period boundary,
// not at the run's now. Credits are applied as of the boundary — a grant that
// expired after it still covers that period — and a credit-covered invoice's
// paid_at lands there too. Applying at now would skip those grants and charge
// the card for what they covered.
func TestCycleClose_CollectsAtThePeriodBoundary(t *testing.T) {
	periodStart := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	subs := &mockSubs{
		subs: map[string]domain.Subscription{
			"sub_1": {
				ID: "sub_1", TenantID: "t1", CustomerID: "cus_1",
				PlanID:                    "pln_1",
				Status:                    domain.SubscriptionActive,
				CurrentBillingPeriodStart: &periodStart, CurrentBillingPeriodEnd: &periodEnd,
			},
		},
		cycleUpdated: make(map[string]bool),
	}
	invoices := &mockInvoices{}
	applier := &anchorCreditApplier{inv: invoices}
	runAt := time.Date(2026, 7, 1, 0, 0, 1, 0, time.UTC) // three periods due: May 1, Jun 1, Jul 1
	engine := wireBaseTax(NewEngine(subs, callsUsage(1000), callsPricing(), invoices, applier, &mockSettings{}, nil, nil, clock.NewFake(runAt)))

	if _, errs := engine.RunCycle(postgres.WithLivemode(context.Background(), true), 50, nil); len(errs) > 0 {
		t.Fatalf("RunCycle: %v", errs)
	}
	want := []time.Time{periodEnd, periodEnd.AddDate(0, 1, 0), periodEnd.AddDate(0, 2, 0)}
	if len(applier.at) != len(want) {
		t.Fatalf("credit applies = %d (%v), want %d", len(applier.at), applier.at, len(want))
	}
	for i, at := range applier.at {
		if !at.Equal(want[i]) {
			t.Errorf("apply %d at %v, want the period boundary %v (not the run's now %v)", i, at, want[i], runAt)
		}
	}
}

// refusingCharger fails definitely with no decline code and no card error:
// a Stripe invalid_request ("No such PaymentMethod").
// Records payment_status='failed' on store first, as the real charger does.
type refusingCharger struct{ store *mockInvoices }

func (c refusingCharger) ChargeInvoice(_ context.Context, _ string, inv domain.Invoice, _ domain.ChargeHold, _, _ string) (domain.Invoice, error) {
	c.store.stampPaymentStatus(inv.ID, domain.PaymentFailed)
	return inv, &payment.PaymentError{Message: "No such PaymentMethod"}
}

// Any DEFINITE failure takes the invoice out of the queue, not only a decline
// with a decline_code: the charger has already marked it failed, so the queue
// flag must not stay set beside it.
func TestCollect_DefiniteFailureWithoutDeclineCode_ClearsFlag(t *testing.T) {
	e, invoices, _, inv := collectFixture()
	e.paymentSetups = &fakePaymentSetups{ready: true, stripeCustomerID: "cus_stripe"}
	e.charger = refusingCharger{store: invoices}

	if _, err := e.collectOne(postgres.WithLivemode(context.Background(), false), inv, nil); err == nil {
		t.Error("an unusual refusal is surfaced to the caller, got no error")
	}
	if autoChargePending(t, invoices, inv.ID) {
		t.Error("a definite failure must clear the queue flag: the sweep must not charge it again")
	}
}

// The finalize-time collect's WARN says what really happens next (min-charge
// check 2026-10-22, finding 4.2). It used to say "the auto-charge sweep will
// retry" for every failure, but the sweep only charges a queued, pending
// invoice: a definite refusal leaves the queue and an unclear answer moves
// the invoice to 'unknown'.
func TestCollectFailureNext(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"definite refusal", fmt.Errorf("charge invoice inv_1 refused: %w", &payment.PaymentError{Message: "Invalid integer"}), "out of the auto-charge queue"},
		{"unclear answer", fmt.Errorf("charge invoice inv_1: %w", &payment.PaymentError{Message: "An unknown error occurred", Unknown: true}), "asks Stripe what happened"},
		{"charged, and the settle failed", fmt.Errorf("charge invoice inv_1: %w", &payment.ChargedNotSavedError{PaymentIntentID: "pi_1", Cause: errors.New("deadline")}), "Stripe took the payment"},
		{"database error before the charge", fmt.Errorf("reload invoice inv_1 after claim: %w", errors.New("conn reset")), "auto-charge sweep will retry"},
	} {
		got := collectFailureNext(tc.err)
		if !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want it to say %q", tc.name, got, tc.want)
		}
		if tc.want != "auto-charge sweep will retry" && strings.Contains(got, "sweep will retry") {
			t.Errorf("%s: %q promises a sweep retry that never comes", tc.name, got)
		}
	}
}

// belowMinimumCharger answers as payment.Stripe does when Stripe refuses the
// amount as below its minimum charge: the charger has marked the invoice
// failed, and left it queued.
type belowMinimumCharger struct{ store *mockInvoices }

func (c belowMinimumCharger) ChargeInvoice(_ context.Context, _ string, inv domain.Invoice, _ domain.ChargeHold, _, _ string) (domain.Invoice, error) {
	c.store.stampPaymentStatus(inv.ID, domain.PaymentFailed)
	return domain.Invoice{}, &payment.BelowMinimumError{Message: "Amount must be at least $0.50 usd"}
}

// A refusal below Stripe's minimum is a normal outcome of the sweep, not an
// error, and it takes the invoice out of the queue.
func TestCollectOne_BelowMinimumLeavesTheQueue(t *testing.T) {
	e, invoices, notifier, inv := collectFixture()
	e.paymentSetups = &fakePaymentSetups{ready: true, stripeCustomerID: "cus_stripe"}
	e.charger = belowMinimumCharger{store: invoices}

	if _, err := e.collectOne(postgres.WithLivemode(context.Background(), false), inv, nil); err != nil {
		t.Fatalf("err = %v, want none", err)
	}
	if autoChargePending(t, invoices, inv.ID) || len(notifier.sent) != 0 {
		t.Errorf("queued %v, invoice emails %d; want not queued and 0", autoChargePending(t, invoices, inv.ID), len(notifier.sent))
	}
}

// collectEach runs collectOne on each invoice, as a sweep does, and
// adds up what it charged and the errors.
func collectEach(e *Engine, ctx context.Context, invs []domain.Invoice, at *time.Time) (int, []error) {
	charged := 0
	var errs []error
	for _, inv := range invs {
		collected, err := e.collectOne(ctx, inv, at)
		if collected {
			charged++
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return charged, errs
}

// cardRefusingCharger is refused by the card with no decline code (a
// card_error that carries only a code, such as processing_error). Records
// payment_status='failed' on store first, as the real charger does.
type cardRefusingCharger struct{ store *mockInvoices }

func (c cardRefusingCharger) ChargeInvoice(_ context.Context, _ string, inv domain.Invoice, _ domain.ChargeHold, _, _ string) (domain.Invoice, error) {
	c.store.stampPaymentStatus(inv.ID, domain.PaymentFailed)
	return inv, &payment.PaymentError{Message: "An error occurred while processing your card.", Card: true}
}

// A card refusal with no decline code is a decline: the charger has already
// marked the invoice failed, so collection returns no error and the queue
// flag does not stay set beside it.
func TestCollect_CardRefusalWithoutDeclineCodeIsADecline(t *testing.T) {
	e, invoices, _, inv := collectFixture()
	e.paymentSetups = &fakePaymentSetups{ready: true, stripeCustomerID: "cus_stripe"}
	e.charger = cardRefusingCharger{store: invoices}

	if _, err := e.collectOne(postgres.WithLivemode(context.Background(), false), inv, nil); err != nil {
		t.Errorf("error = %v, want none: a card refusal is the customer's to fix, not an error", err)
	}
	if autoChargePending(t, invoices, inv.ID) {
		t.Error("a definite failure must clear the queue flag: the sweep must not charge it again")
	}
}

// Whether the collection sweep fails on a definite refusal with no decline
// code: a card refusal does not (the sweep counts no error); an invalid
// request does, as a fault of the request, so the sweep's failed count shows
// it.
func TestCollect_RefusalWithoutDeclineCode_WhenTheSweepFails(t *testing.T) {
	for _, c := range []struct {
		name    string
		charger func(*mockInvoices) InvoiceCharger
		errs    int
	}{
		{"a card refusal", func(m *mockInvoices) InvoiceCharger { return cardRefusingCharger{store: m} }, 0},
		{"an invalid request", func(m *mockInvoices) InvoiceCharger { return refusingCharger{store: m} }, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			inv, _, _, engine := leftHarness(t)
			engine.charger = c.charger(inv)
			if _, errs := engine.CollectQueuedInvoices(postgres.WithLivemode(context.Background(), true), 50, nil); len(errs) != c.errs {
				t.Errorf("errors = %v, want %d", errs, c.errs)
			}
		})
	}
}

// A charge whose answer is unclear (an Unknown PaymentError), or whose error
// did not come from Stripe (a config or infrastructure error), is an error
// the sweep counts. The invoice stays queued, and its hold stays with the
// charger, which owns it once ChargeInvoice is called.
func TestCollect_UnclearOrNonStripeChargeError_IsCountedAndStaysQueued(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
	}{
		{"an unclear answer", &payment.PaymentError{Message: "An unknown error occurred", Unknown: true}},
		{"an error that did not come from Stripe", errors.New("stripe client not configured")},
	} {
		t.Run(c.name, func(t *testing.T) {
			inv, _, _, engine := leftHarness(t)
			engine.charger = &answerCharger{store: inv, err: c.err, keepHold: true}

			if _, errs := engine.CollectQueuedInvoices(postgres.WithLivemode(context.Background(), true), 50, nil); len(errs) != 1 || !errors.Is(errs[0], c.err) {
				t.Fatalf("errors = %v, want this charge's error: the sweep counts it", errs)
			}
			if !inv.invoices[0].AutoChargePending {
				t.Error("the invoice must stay queued")
			}
			if !inv.holdSet("inv_1") {
				t.Error("the collect released a hold the charger owns")
			}
		})
	}
}
