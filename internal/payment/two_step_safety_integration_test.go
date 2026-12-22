package payment

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/email"
)

// The two-step charge's safety rule (ADR-137): a confirm is only ever sent for
// a PaymentIntent the invoice already names as an unknown outcome, written by
// a compare-and-set that needs the charger's live hold. These tests break it
// from the sides the independent reviews found (2026-11-10): a stamp that
// fails, a confirm that fails before or after it reached Stripe, a cancel
// Stripe refuses, a PaymentIntent gone from the account.

// confirmFailer is the rig's fake Stripe with a confirm that fails before it
// reaches Stripe (as LiveStripeClient's does when the credentials cannot be
// read, or Stripe refuses the key), or that goes through and then answers
// with an error (a resend's 429 hiding the first send).
type confirmFailer struct {
	*fakeStripe
	mu          sync.Mutex
	confirmErrs []error
	chargedThen error
}

func (c *confirmFailer) ConfirmPaymentIntent(ctx context.Context, id string, p PaymentIntentParams) (PaymentIntentResult, error) {
	c.mu.Lock()
	if len(c.confirmErrs) > 0 {
		err := c.confirmErrs[0]
		c.confirmErrs = c.confirmErrs[1:]
		c.mu.Unlock()
		return PaymentIntentResult{}, err
	}
	after := c.chargedThen
	c.chargedThen = nil
	c.mu.Unlock()
	res, err := c.fakeStripe.ConfirmPaymentIntent(ctx, id, p)
	if after != nil && err == nil {
		return PaymentIntentResult{}, after
	}
	return res, err
}

// rewire rebuilds r.stripe (as newChargeRig does) on client c.
func (r *chargeRig) rewire(c StripeClient) {
	sender := email.NewOutboxSender(email.NewOutboxStore(r.db))
	emails := shEmails{store: r.customers}
	r.stripe = NewStripe(c, r.invoices, NewPostgresWebhookStore(r.db), nil)
	r.stripe.SetCardFetcher(shCards{})
	r.stripe.SetAnomalyRecorder(r.invoices)
	r.stripe.SetEmailReceipt(sender, emails)
	r.stripe.SetEmailPaymentFailed(sender, emails)
	r.rec = NewReconciler(r.fake, r.invoices, r.stripe, time.Minute)
}

// succeededFor lists the invoice's PaymentIntents at Stripe that took money.
func (r *chargeRig) succeededFor(invoiceID string) []string {
	r.fake.mu.Lock()
	defer r.fake.mu.Unlock()
	var ids []string
	for _, pi := range r.fake.pis {
		if pi.invoiceID == invoiceID && pi.status == "succeeded" {
			ids = append(ids, pi.id)
		}
	}
	return ids
}

// failPendingSave fails the charge's pending save, as a database fault would.
type failPendingSave struct{ InvoiceUpdater }

func (failPendingSave) StampPendingConfirm(context.Context, string, domain.InvoiceChargeAttempt, domain.ChargeHold, int64) (domain.Invoice, bool, error) {
	return domain.Invoice{}, false, errors.New("database unavailable")
}

// A failed pending save stops the charge before the confirm: nothing is
// confirmed, and the attempt is over. The hold is released and the counter
// moved together, so the retry creates a new PaymentIntent under a new key
// and confirms that one. The first stays unconfirmed at Stripe and takes no
// money. (The old key is not reused: the charger cannot tell why its stamp
// failed.)
func TestTwoStep_PendingSaveFails_NoConfirmSent(t *testing.T) {
	r := newChargeRig(t, "TS Save Fails")
	inv := r.seed("INV-TS-SAVEFAIL")
	r.stripe.invoices = failPendingSave{InvoiceUpdater: r.invoices}
	_, err := r.chargeAs(r.ctx, autoCharge, inv.ID, "pm_card_1")
	r.stripe.invoices = r.invoices
	if !errors.Is(err, ErrPaymentTransient) {
		t.Fatalf("err = %v, want ErrPaymentTransient (nothing confirmed)", err)
	}
	if r.fake.confirms != 0 {
		t.Fatalf("confirms = %d after the pending save failed, want 0", r.fake.confirms)
	}
	if got := r.get(inv.ID); got.PaymentStatus != domain.PaymentPending || got.ChargeAttemptSeq != inv.ChargeAttemptSeq+1 || r.hold(inv.ID) != nil {
		t.Fatalf("after the failed save: %s seq %d hold %v, want pending, seq %d, hold released", got.PaymentStatus, got.ChargeAttemptSeq, r.hold(inv.ID), inv.ChargeAttemptSeq+1)
	}
	first := r.fake.onlyPI()
	paid, err := r.chargeAs(r.ctx, autoCharge, inv.ID, "pm_card_1")
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if paid.StripePaymentIntentID == first.id || r.fake.countPIs() != 2 {
		t.Fatalf("the retry paid on %s with %d PaymentIntents at Stripe, want a new one (2 in all)", paid.StripePaymentIntentID, r.fake.countPIs())
	}
	if st := r.fake.pi(first.id).status; st != "requires_confirmation" {
		t.Fatalf("the first PaymentIntent is %s, want it never confirmed", st)
	}
	got := r.get(inv.ID)
	if got.Status != domain.InvoicePaid || got.AmountPaidCents != rigDue || r.hold(inv.ID) != nil {
		t.Fatalf("after the retry: %s with %d paid, hold %v; want paid in full and no hold", got.Status, got.AmountPaidCents, r.hold(inv.ID))
	}
	if ids := r.succeededFor(inv.ID); len(ids) != 1 || ids[0] != paid.StripePaymentIntentID {
		t.Fatalf("PaymentIntents that took money = %v, want only %s", ids, paid.StripePaymentIntentID)
	}
	if n := r.events(domain.EventPaymentSucceeded, inv.ID); n != 1 {
		t.Errorf("payment.succeeded rows = %d, want 1", n)
	}
}

// A confirm that fails before it is sent (the credentials could not be read)
// and one that charged and then got a 429 on stripe-go's resend both leave
// the invoice unknown on the PaymentIntent it was stamped with. So neither
// needs a rule of its own: the unknown sweep reads that PaymentIntent, and
// either cancels it (the next charge pays once on a new one) or records its
// payment. Under the first form of this design these were the replayed-create
// double charges of review 1.
func TestTwoStep_ConfirmFails_ResolvedByReadingTheStampedPaymentIntent(t *testing.T) {
	t.Run("never sent: credentials unreadable", func(t *testing.T) {
		r := newChargeRig(t, "TS Confirm Not Sent")
		r.rewire(&confirmFailer{fakeStripe: r.fake, confirmErrs: []error{ErrStripeCredentialsUnavailable}})
		inv := r.seed("INV-TS-NOTSENT")
		_, err := r.chargeAs(r.ctx, autoCharge, inv.ID, "pm_card_1")
		if pe := (*PaymentError)(nil); !errors.As(err, &pe) || !pe.Unknown {
			t.Fatalf("err = %v, want an unknown outcome", err)
		}
		if errors.Is(err, domain.ErrChargeNotConfirmed) {
			t.Fatalf("err = %v matches ErrChargeNotConfirmed, but the invoice is already unknown on its PaymentIntent, which the unknown sweep must read", err)
		}
		piA := r.fake.onlyPI()
		if got := r.get(inv.ID); got.PaymentStatus != domain.PaymentUnknown || got.StripePaymentIntentID != piA.id || piA.status != "requires_confirmation" {
			t.Fatalf("after the charge: %s on %q, PaymentIntent %s; want unknown on %s, unconfirmed", got.PaymentStatus, got.StripePaymentIntentID, piA.status, piA.id)
		}
		r.assertNoSecondCharge(inv.ID)
		r.ageUpdated(inv.ID, 6*time.Minute)
		r.runClean()
		if st := r.fake.pi(piA.id).status; st != "canceled" {
			t.Fatalf("the never-confirmed PaymentIntent is %s, want canceled", st)
		}
		if _, err := r.chargeAs(r.ctx, autoCharge, inv.ID, "pm_card_1"); err != nil {
			t.Fatalf("the next charge: %v", err)
		}
		if ids := r.succeededFor(inv.ID); len(ids) != 1 || ids[0] == piA.id {
			t.Fatalf("succeeded PaymentIntents = %v, want one, and not the canceled %s", ids, piA.id)
		}
	})
	t.Run("charged, then a 429 on the resend", func(t *testing.T) {
		r := newChargeRig(t, "TS Confirm 429")
		r.rewire(&confirmFailer{fakeStripe: r.fake, chargedThen: fmt.Errorf("%w: stripe rate limit: Request rate limit exceeded", ErrPaymentTransient)})
		inv := r.seed("INV-TS-429")
		_, err := r.chargeAs(r.ctx, autoCharge, inv.ID, "pm_card_1")
		if pe := (*PaymentError)(nil); !errors.As(err, &pe) || !pe.Unknown {
			t.Fatalf("err = %v, want an unknown outcome", err)
		}
		piA := r.fake.onlyPI()
		if got := r.get(inv.ID); got.PaymentStatus != domain.PaymentUnknown || got.StripePaymentIntentID != piA.id || r.hold(inv.ID) == nil {
			t.Fatalf("after the charge: %s on %q hold %v; want unknown on %s, held", got.PaymentStatus, got.StripePaymentIntentID, r.hold(inv.ID), piA.id)
		}
		r.assertNoSecondCharge(inv.ID)
		r.ageUpdated(inv.ID, 6*time.Minute)
		r.runClean()
		r.assertPaidAndHoldFreed(inv.ID, piA.id)
		if ids := r.succeededFor(inv.ID); len(ids) != 1 {
			t.Fatalf("succeeded PaymentIntents = %v, want only %s", ids, piA.id)
		}
	})
}

// The reconciler's never-confirmed branch: if its cancel is refused (a late
// confirm went through), the invoice stays unknown on its payment and is then
// recorded paid.
func TestTwoStep_Reconciler_CancelRefused_DoesNotEndTheAttempt(t *testing.T) {
	r := newChargeRig(t, "TS Reconciler Cancel Refused")
	inv := r.seed("INV-TS-RECCANCEL")
	r.fake.queueConfirm(fakeMode{kind: fakeConfirmNeverArrived})
	if _, err := r.chargeAs(r.ctx, autoCharge, inv.ID, "pm_card_1"); err == nil {
		t.Fatal("want the unclear error")
	}
	pi := r.fake.onlyPI()
	var once sync.Once
	r.fake.afterRead = func() { once.Do(func() { r.fake.setStatus(pi.id, "succeeded") }) }
	r.ageUpdated(inv.ID, 5*time.Minute)
	_ = r.run() // the refused cancel is a reconciler error: expected
	r.fake.afterRead = nil

	if got := r.get(inv.ID); got.PaymentStatus != domain.PaymentUnknown || got.StripePaymentIntentID != pi.id {
		t.Fatalf("after a refused cancel: %s on %q, want still unknown on %q", got.PaymentStatus, got.StripePaymentIntentID, pi.id)
	}
	r.assertNoSecondCharge(inv.ID)
	r.ageUpdated(inv.ID, 5*time.Minute)
	r.runClean()
	r.assertPaidAndHoldFreed(inv.ID, pi.id)
}

// The charge's PaymentIntent is not in the tenant's Stripe account any more
// (the account was switched): a refusal that will not heal. The invoice stays
// unknown on it, so nothing charges it again, the check is stamped so it
// rotates, and void is the exit.
func TestUnknown_PaymentIntentGoneFromAccount_KeptAndStamped(t *testing.T) {
	r := newChargeRig(t, "SH PI Gone")
	inv := r.seed("INV-SH-PIGONE")
	charged := r.crashAfterCharge(inv, autoCharge, "")
	r.fake.mu.Lock()
	r.fake.pis = nil // the account Stripe reads no longer has it
	r.fake.mu.Unlock()
	r.ageHold(inv.ID, endedHoldAge)
	_ = r.run()
	got := r.get(inv.ID)
	if got.PaymentStatus != domain.PaymentUnknown || got.StripePaymentIntentID != charged.id {
		t.Fatalf("after the check: %s on %q; want still unknown on %q", got.PaymentStatus, got.StripePaymentIntentID, charged.id)
	}
	if got.ProviderSyncedAt == nil {
		t.Error("the check was not stamped")
	}
	if _, err := r.chargeAs(r.ctx, autoCharge, inv.ID, "pm_card_1"); !errors.Is(err, errNotClaimed) {
		t.Errorf("a charge on the unknown invoice: err = %v, want its claim refused", err)
	}
	if _, err := r.invSvc.Void(r.ctx, r.tenantID, inv.ID); err != nil {
		t.Fatalf("void: %v, want allowed (the exit when Stripe can never answer)", err)
	}
}

// Review 2, finding 2. The confirm charges, the reply is lost, and stripe-go's
// resend gets a 401 (the key rolled in those seconds). The hold is kept, so a
// charge on another card (a new key) cannot start; once the key works the
// sweep reads the attempt's PaymentIntent and records the payment. Main
// released the hold here and relied on the webhook.
func TestTwoStep_ConfirmKeyRefusedAfterCharge_HoldKept_NoSecondCharge(t *testing.T) {
	r := newChargeRig(t, "TS Confirm 401")
	cf := &confirmFailer{fakeStripe: r.fake, chargedThen: &StripeKeyError{Reason: StripeKeyRejected, Message: "Invalid API Key provided"}}
	r.rewire(cf)
	inv := r.seed("INV-TS-401")
	_, err := r.chargeAs(r.ctx, collect, inv.ID, "pm_card_1")
	var ke *StripeKeyError
	if !errors.As(err, &ke) || !errors.Is(err, ErrPaymentTransient) {
		t.Fatalf("charge 1: err = %v, want the key error (still transient)", err)
	}
	first := r.fake.onlyPI()
	if r.hold(inv.ID) == nil {
		t.Fatal("hold released on a 401 after the confirm: its first send may have charged")
	}
	if _, err := r.chargeAs(r.ctx, collect, inv.ID, "pm_card_2"); !errors.Is(err, errNotClaimed) {
		t.Fatalf("charge 2 on another card: err = %v, want its claim refused while the hold stands", err)
	}
	r.ageHold(inv.ID, endedHoldAge)
	r.runClean()
	if ids := r.succeededFor(inv.ID); len(ids) != 1 {
		t.Fatalf("succeeded PaymentIntents = %v, want only %s", ids, first.id)
	}
	r.assertPaidOnce(inv.ID, first.id)
}

// The same refusal on the create moves no money: the hold is released and
// the next charge goes ahead once the key works.
func TestTwoStep_CreateKeyRefused_HoldReleased(t *testing.T) {
	r := newChargeRig(t, "TS Create 401")
	r.rewire(&createFailer{fakeStripe: r.fake, err: &StripeKeyError{Reason: StripeKeyRejected, Message: "Invalid API Key provided"}})
	inv := r.seed("INV-TS-C401")
	var ke *StripeKeyError
	if _, err := r.chargeAs(r.ctx, collect, inv.ID, "pm_card_1"); !errors.As(err, &ke) {
		t.Fatalf("err = %v, want the key error", err)
	}
	if r.hold(inv.ID) != nil {
		t.Fatal("hold kept on a create-time key refusal: no money can have moved, Collect would wait for nothing")
	}
	if _, err := r.chargeAs(r.ctx, collect, inv.ID, "pm_card_1"); err != nil {
		t.Fatalf("after the key was fixed: %v", err)
	}
}

// Once Stripe has answered no, the charge is over and the write that records
// the answer frees its hold: the operator can void the invoice at once. A
// refusal is recorded even when the caller's deadline ended as Stripe
// answered.
func TestTwoStep_StripeAnsweredNo_VoidGoesThroughAtOnce(t *testing.T) {
	t.Run("the create is refused as the caller's deadline ends", func(t *testing.T) {
		r := newChargeRig(t, "TS Refused Then Void")
		ctx, cancel := context.WithCancel(r.ctx)
		defer cancel()
		r.rewire(&createFailer{fakeStripe: r.fake, onFail: cancel, err: &PaymentError{Message: "No such customer"}})
		inv := r.seed("INV-TS-REFUSED")
		if _, err := r.chargeAs(ctx, autoCharge, inv.ID, "pm_card_1"); err == nil {
			t.Fatal("want the refusal")
		}
		if got := r.get(inv.ID); got.PaymentStatus != domain.PaymentFailed || got.LastPaymentError != "No such customer" {
			t.Fatalf("invoice %s (%q), want failed with Stripe's reason", got.PaymentStatus, got.LastPaymentError)
		}
		if _, err := r.invSvc.Void(r.ctx, r.tenantID, inv.ID); err != nil {
			t.Fatalf("void: %v", err)
		}
	})
	t.Run("the card is declined", func(t *testing.T) {
		r := newChargeRig(t, "TS Declined Then Void")
		inv := r.seed("INV-TS-DECLINED")
		r.fake.queueConfirm(fakeMode{kind: fakeDecline})
		if _, err := r.chargeAs(r.ctx, autoCharge, inv.ID, "pm_card_1"); err == nil {
			t.Fatal("want the decline")
		}
		if _, err := r.invSvc.Void(r.ctx, r.tenantID, inv.ID); err != nil {
			t.Fatalf("void: %v", err)
		}
	})
}

// createFailer is the rig's fake Stripe with a create that fails once.
// onFail, when set, runs as it fails.
type createFailer struct {
	*fakeStripe
	mu     sync.Mutex
	err    error
	onFail func()
}

func (c *createFailer) CreateUnconfirmedPaymentIntent(ctx context.Context, p PaymentIntentParams) (PaymentIntentResult, error) {
	c.mu.Lock()
	err := c.err
	c.err = nil
	c.mu.Unlock()
	if err != nil {
		if c.onFail != nil {
			c.onFail()
		}
		return PaymentIntentResult{}, err
	}
	return c.fakeStripe.CreateUnconfirmedPaymentIntent(ctx, p)
}

// Docs review, 2026-11-10. An unknown invoice whose PaymentIntent Stripe will
// not return is stamped when the read fails, so it moves to the back of the
// unknown sweep's queue instead of heading it every tick and starving newer
// unclear charges.
func TestReconcile_ReadFails_StampedSoTheQueueRotates(t *testing.T) {
	r := newChargeRig(t, "Reconcile Read Fails")
	inv := r.seed("INV-RC-READFAIL")
	r.exec(`UPDATE invoices SET payment_status = 'unknown', stripe_payment_intent_id = 'pi_not_in_this_account',
		updated_at = now() - interval '10 minutes', provider_synced_at = NULL WHERE id = $1`, inv.ID)
	if errs := r.run(); len(errs) == 0 {
		t.Fatal("setup: want the reconciler's read to fail")
	}
	got := r.get(inv.ID)
	if got.ProviderSyncedAt == nil {
		t.Fatal("a failed read left the row unstamped: it heads the unknown sweep's queue every tick")
	}
	if got.PaymentStatus != domain.PaymentUnknown {
		t.Errorf("payment_status = %s, want still unknown", got.PaymentStatus)
	}
}

// A 429 on the create means at most an unconfirmed PaymentIntent exists,
// which can take nothing, so the hold is released at once and the counter
// kept: the next charge sends the same key, which hands it the PaymentIntent
// the first create made if Stripe made one, and pays once.
func TestTwoStep_Create429_HoldReleased_NextChargeSendsTheSameKey(t *testing.T) {
	r := newChargeRig(t, "TS Create 429")
	r.rewire(&createFailer{fakeStripe: r.fake, err: fmt.Errorf("%w: stripe rate limit: Request rate limit exceeded", ErrPaymentTransient)})
	inv := r.seed("INV-TS-C429")
	if _, err := r.chargeAs(r.ctx, autoCharge, inv.ID, "pm_card_1"); !errors.Is(err, ErrPaymentTransient) {
		t.Fatalf("err = %v, want transient", err)
	}
	if r.hold(inv.ID) != nil {
		t.Fatal("hold kept after a 429 on the create: no money can have moved")
	}
	if got := r.get(inv.ID).ChargeAttemptSeq; got != inv.ChargeAttemptSeq {
		t.Fatalf("counter %d after a 429 on the create, want %d: the next charge must send the same key", got, inv.ChargeAttemptSeq)
	}
	if _, err := r.chargeAs(r.ctx, autoCharge, inv.ID, "pm_card_1"); err != nil {
		t.Fatalf("the next charge: %v", err)
	}
	if want := ChargeIdempotencyKey(inv.ID, inv.ChargeAttemptSeq, ""); r.fake.onlyPI().key != want {
		t.Errorf("the next charge's key = %q, want the 429's %q", r.fake.onlyPI().key, want)
	}
	if ids := r.succeededFor(inv.ID); len(ids) != 1 {
		t.Fatalf("succeeded PaymentIntents = %v, want one", ids)
	}
}
