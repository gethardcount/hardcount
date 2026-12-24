package payment

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/email"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
	"github.com/gethardcount/hardcount/internal/webhook"
)

// Each test interrupts a charge on a real database, with only Stripe faked
// (fakeStripe): a crash before the request leaves, a crash after Stripe
// charged, the caller's deadline ending during the call, or an unclear
// answer from Stripe. Then it checks:
//
//   - No path charges the invoice a second time while its earlier charge may
//     have taken money (#976, ADR-127): the PaymentIntents at Stripe are
//     counted, not only the invoice's state.
//   - The charge ends the way Stripe says. For a charge whose PaymentIntent
//     is on the invoice, the reconciler records what that payment did; the
//     next claim takes the ended hold of one whose PaymentIntent never got
//     there.

const rigDue = int64(5000)

// chargeRig is the charge path on a real database.
type chargeRig struct {
	t         *testing.T
	db        *postgres.DB
	ctx       context.Context
	tenantID  string
	invoices  *invoice.PostgresStore
	customers *customer.PostgresStore
	invSvc    *invoice.Service
	fake      *fakeStripe
	stripe    *Stripe
	rec       *Reconciler
	checkout  *CheckoutSessionStore
}

type shEmails struct{ store *customer.PostgresStore }

func (r shEmails) GetCustomerEmail(ctx context.Context, tenantID, customerID string) (string, string, []string, error) {
	c, err := r.store.Get(ctx, tenantID, customerID)
	if err != nil {
		return "", "", nil, err
	}
	return c.Email, c.DisplayName, c.AdditionalEmails, nil
}

type shCards struct{}

func (shCards) FetchCardDetails(context.Context, string) (CardDetails, error) {
	return CardDetails{Brand: "visa", Last4: "4242"}, nil
}

func (shCards) FetchCardForPaymentIntent(context.Context, string) (CardDetails, error) {
	return CardDetails{Brand: "visa", Last4: "4242"}, nil
}

// newChargeRig wires the charge path and the reconciler as router.go does, on the
// real invoice store, webhook outbox and email outbox.
func newChargeRig(t *testing.T, name string) *chargeRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	r := &chargeRig{t: t, db: db, ctx: postgres.WithLivemode(context.Background(), false)}
	r.tenantID = testutil.CreateTestTenant(t, db, name)
	r.invoices = invoice.NewPostgresStore(db)
	outbox := webhook.NewOutboxStore(db)
	r.invoices.SetOutboxEnqueuer(outbox)
	r.customers = customer.NewPostgresStore(db)
	r.invSvc = testparts.Fill(invoice.NewService(r.invoices, clock.Real(), tenant.NewSettingsStore(db)))
	sender := email.NewOutboxSender(email.NewOutboxStore(db))
	emails := shEmails{store: r.customers}
	r.fake = newFakeStripe()

	r.stripe = NewStripe(r.fake, r.invoices, NewPostgresWebhookStore(db), nil)
	r.stripe.SetCardFetcher(shCards{})
	r.stripe.SetAnomalyRecorder(r.invoices)
	r.stripe.SetEmailReceipt(sender, emails)
	r.stripe.SetEmailPaymentFailed(sender, emails)
	r.rec = NewReconciler(r.fake, r.invoices, r.stripe, time.Minute)
	r.checkout = NewCheckoutSessionStore(db)
	return r
}

// seed creates a customer with an email and a Stripe customer, and a
// finalized, unpaid invoice queued for collection: what every charge starts
// from.
func (r *chargeRig) seed(num string) domain.Invoice {
	r.t.Helper()
	cust, err := r.customers.Create(r.ctx, r.tenantID, domain.Customer{
		ExternalID: "ext_" + num, DisplayName: num, Email: "billing@" + num + ".test",
	})
	if err != nil {
		r.t.Fatalf("create customer: %v", err)
	}
	if err := r.customers.SetStripeCustomerID(r.ctx, r.tenantID, cust.ID, "cus_stripe_"+num); err != nil {
		r.t.Fatalf("set stripe customer: %v", err)
	}
	now := time.Now().UTC()
	inv, err := testutil.CreateInvoice(r.ctx, r.invoices, r.tenantID, domain.Invoice{
		CustomerID: cust.ID, InvoiceNumber: num, Status: domain.InvoiceFinalized,
		PaymentStatus: domain.PaymentPending, Currency: "USD", SubtotalCents: rigDue,
		TotalAmountCents: rigDue, AmountDueCents: rigDue,
		BillingPeriodStart: now.Add(-time.Hour), BillingPeriodEnd: now, IssuedAt: &now,
	}, nil)
	if err != nil {
		r.t.Fatalf("create invoice: %v", err)
	}
	return inv
}

func stripeCustomerOf(inv domain.Invoice) string { return "cus_stripe_" + inv.InvoiceNumber }

type chargeKind string

const (
	autoCharge chargeKind = "auto-charge"
	collect    chargeKind = "Collect payment"
)

// errNotClaimed: the initiator's claim refused the invoice, so it charged
// nothing.
var errNotClaimed = errors.New("claim refused")

// chargeAs runs one charge initiator the way production does: take its claim
// on the invoice, re-read it, then charge the given card under the claim.
func (r *chargeRig) chargeAs(ctx context.Context, kind chargeKind, invoiceID, card string) (domain.Invoice, error) {
	c, err := r.claim(kind, invoiceID)
	if err != nil {
		return domain.Invoice{}, fmt.Errorf("claim: %w", err)
	}
	if !c.ok() {
		return domain.Invoice{}, errNotClaimed
	}
	inv, err := r.invoices.Get(r.ctx, r.tenantID, invoiceID)
	if err != nil {
		return domain.Invoice{}, err
	}
	return r.chargeUnder(ctx, c, inv, card)
}

// crash runs fn and reports whether it died at a fakeCrash: what a crash
// leaves committed is what the rest of the test sees.
func crash(fn func()) (crashed bool) {
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(fakeCrash); !ok {
				panic(p)
			}
			crashed = true
		}
	}()
	fn()
	return false
}

func (r *chargeRig) exec(q string, args ...any) {
	r.t.Helper()
	tx, err := r.db.BeginTx(r.ctx, postgres.TxBypass, "")
	if err != nil {
		r.t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(r.ctx, q, args...); err != nil {
		r.t.Fatalf("%s: %v", q, err)
	}
	if err := tx.Commit(); err != nil {
		r.t.Fatal(err)
	}
}

func (r *chargeRig) count(q string, args ...any) int {
	r.t.Helper()
	tx, err := r.db.BeginTx(r.ctx, postgres.TxBypass, "")
	if err != nil {
		r.t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	var n int
	if err := tx.QueryRowContext(r.ctx, q, args...).Scan(&n); err != nil {
		r.t.Fatalf("count %q: %v", q, err)
	}
	return n
}

// hold reads the invoice's charge hold: nil when none is set.
func (r *chargeRig) hold(invoiceID string) *time.Time {
	r.t.Helper()
	tx, err := r.db.BeginTx(r.ctx, postgres.TxBypass, "")
	if err != nil {
		r.t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	var h sql.NullTime
	if err := tx.QueryRowContext(r.ctx, `SELECT auto_charge_claimed_until FROM invoices WHERE id = $1`, invoiceID).Scan(&h); err != nil {
		r.t.Fatalf("read hold: %v", err)
	}
	if !h.Valid {
		return nil
	}
	return &h.Time
}

// ageHold moves a set hold into the past by age, past its end: what a
// crashed or timed-out charger leaves once its five minutes are over. It
// also forgets any earlier check of the row.
func (r *chargeRig) ageHold(invoiceID string, age time.Duration) {
	// The hold and the invoice's last write both move back: a hold that
	// ended age ago belongs to a charge that began before that.
	r.exec(`UPDATE invoices SET
			auto_charge_claimed_until = now() - make_interval(secs => $2),
			updated_at = LEAST(updated_at, now() - make_interval(secs => $2)),
			provider_synced_at = NULL
		WHERE id = $1 AND auto_charge_claimed_until IS NOT NULL`, invoiceID, age.Seconds())
}

// endedHoldAge is how long ago ageHold ends a hold. It is past the one-minute
// wait this rig's unknown sweep keeps after an invoice's last write
// (NewReconciler's olderThan), so that sweep reads the invoice too.
const endedHoldAge = 2 * time.Minute

func (r *chargeRig) run() []error {
	r.t.Helper()
	_, errs := r.rec.Run(r.ctx, 50)
	return errs
}

func (r *chargeRig) runClean() {
	r.t.Helper()
	if errs := r.run(); len(errs) > 0 {
		r.t.Fatalf("reconciler: %v", errs)
	}
}

func (r *chargeRig) get(invoiceID string) domain.Invoice {
	r.t.Helper()
	inv, err := r.invoices.Get(r.ctx, r.tenantID, invoiceID)
	if err != nil {
		r.t.Fatalf("get invoice: %v", err)
	}
	return inv
}

func (r *chargeRig) events(eventType, invoiceID string) int {
	r.t.Helper()
	return r.count(`SELECT count(*) FROM webhook_outbox WHERE tenant_id = $1 AND event_type = $2 AND payload->'invoice'->>'id' = $3`,
		r.tenantID, eventType, invoiceID)
}

func (r *chargeRig) receipts() int {
	r.t.Helper()
	return r.count(`SELECT count(*) FROM email_outbox WHERE tenant_id = $1 AND email_type = $2`, r.tenantID, email.TypePaymentReceipt)
}

// assertNoSecondCharge runs every way a second payment could start, with the
// customer's default card changed, and requires each to charge nothing: the
// auto-charge sweep, Collect payment and the hosted page. The caller passes an
// invoice whose hold is live, or whose earlier charge stamped it unknown.
// It counts the PaymentIntents at Stripe, so a claim that wrongly let a
// charge through fails here even if the invoice state looked fine.
func (r *chargeRig) assertNoSecondCharge(invoiceID string) {
	r.t.Helper()
	before := r.fake.countPIs()
	for _, kind := range []chargeKind{autoCharge, collect} {
		_, err := r.chargeAs(r.ctx, kind, invoiceID, "pm_card_changed")
		if !errors.Is(err, errNotClaimed) {
			r.t.Errorf("%s with a changed card: err = %v, want its claim refused while the earlier charge may have taken money", kind, err)
		}
	}
	inv := r.get(invoiceID)
	if _, _, err := r.checkout.ClaimOpenAudited(r.ctx, r.tenantID, invoiceID, inv.Currency, false, nil); !errors.Is(err, ErrChargeInFlight) {
		r.t.Errorf("hosted page claim: err = %v, want ErrChargeInFlight while the earlier charge may have taken money", err)
		if err == nil {
			// The customer pays on the hosted page: Checkout's own PaymentIntent.
			r.fake.addPI(stripeCustomerOf(inv), invoiceID, PurposeHostedInvoicePay, "succeeded", inv.AmountDueCents)
		}
	}
	if after := r.fake.countPIs(); after != before {
		r.t.Errorf("PaymentIntents at Stripe went from %d to %d: a second payment started while the first may have charged", before, after)
	}
}

// assertPaidOnce checks everything one payment leaves behind, once.
func (r *chargeRig) assertPaidOnce(invoiceID, piID string) {
	r.t.Helper()
	got := r.get(invoiceID)
	if got.Status != domain.InvoicePaid || got.PaymentStatus != domain.PaymentSucceeded || got.StripePaymentIntentID != piID {
		r.t.Errorf("invoice %s/%s with PI %q, want paid/succeeded with %q", got.Status, got.PaymentStatus, got.StripePaymentIntentID, piID)
	}
	if got.AmountPaidCents != rigDue {
		r.t.Errorf("amount_paid = %d, want %d", got.AmountPaidCents, rigDue)
	}
	if h := r.hold(invoiceID); h != nil {
		r.t.Errorf("charge hold still set (%v) on a paid invoice", *h)
	}
	if n := r.events(domain.EventPaymentSucceeded, invoiceID); n != 1 {
		r.t.Errorf("payment.succeeded rows = %d, want 1", n)
	}
	if n := r.events(domain.EventPaymentDuplicateCharge, invoiceID); n != 0 {
		r.t.Errorf("payment.duplicate_charge rows = %d, want 0", n)
	}
	if n := r.receipts(); n != 1 {
		r.t.Errorf("payment receipts = %d, want 1", n)
	}
	if n := r.fake.countPIs(); n != 1 {
		r.t.Errorf("PaymentIntents at Stripe = %d, want exactly 1", n)
	}
}

// crashAfterCharge charges kind and dies after Stripe confirmed the
// PaymentIntent (leaving it in status, default succeeded), before its answer
// was saved. The invoice already names it: the charge stamped it unknown on
// the PaymentIntent before confirming. It returns that PaymentIntent.
func (r *chargeRig) crashAfterCharge(inv domain.Invoice, kind chargeKind, status string) fakePI {
	r.t.Helper()
	r.fake.queueConfirm(fakeMode{kind: fakeCrashAfterCreate, status: status})
	if !crash(func() { _, _ = r.chargeAs(r.ctx, kind, inv.ID, "pm_card_1") }) {
		r.t.Fatal("the charge did not reach the crash point")
	}
	pi := r.fake.piFor(inv.ID)
	if pi.id == "" {
		r.t.Fatalf("setup: Stripe should hold the invoice's PaymentIntent, has %d in all", r.fake.countPIs())
	}
	got := r.get(inv.ID)
	if got.PaymentStatus != domain.PaymentUnknown || got.StripePaymentIntentID != pi.id {
		r.t.Fatalf("after the crash: %s with PI %q, want unknown on %s (stamped before the confirm)", got.PaymentStatus, got.StripePaymentIntentID, pi.id)
	}
	if r.hold(inv.ID) == nil {
		r.t.Fatal("no charge hold after the crash")
	}
	return pi
}

// Stripe took the money and the process died before the result was
// saved; no webhook ever arrives. None of the ways to a second payment gets
// through — a changed card, another charge kind, a key Stripe no longer
// remembers after 24 hours, the hosted page — and one reconciler run records
// the payment Stripe took: paid, one receipt, one payment.succeeded, still
// one PaymentIntent.
func TestInterruptedCharge_CrashAfterStripeCharged_NoSecondPayment(t *testing.T) {
	r := newChargeRig(t, "SH Crash After Charge")
	inv := r.seed("INV-SH-CRASH")
	charged := r.crashAfterCharge(inv, autoCharge, "")

	r.assertNoSecondCharge(inv.ID) // the hold is still live

	// The hold has ended. The invoice still says unknown on the payment, so
	// every claim refuses it.
	r.ageHold(inv.ID, endedHoldAge)
	r.assertNoSecondCharge(inv.ID)

	// Stripe forgets the key, and the hold is 25 hours old.
	r.fake.prune()
	r.ageHold(inv.ID, 25*time.Hour)
	r.assertNoSecondCharge(inv.ID)

	r.runClean()
	r.assertPaidOnce(inv.ID, charged.id)
}

// The caller's deadline ends while Stripe is still confirming
// (auto-charge's 30 s), or the caller is cancelled (a Collect
// request whose browser went away). Either way the invoice already says
// unknown on the PaymentIntent, stamped before the confirm, so there is
// nothing to save once the caller's context is over, and no difference between
// a deadline and a cancellation: the hold stays, nothing charges again, and
// the unknown sweep reads the PaymentIntent by id and records the payment
// once.
func TestInterruptedCharge_CallerDeadlineEndsDuringTheCall(t *testing.T) {
	for _, tc := range []struct {
		kind   chargeKind
		cancel bool // the request context is cancelled, not timed out
	}{
		{kind: autoCharge},
		{kind: collect, cancel: true},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			r := newChargeRig(t, "SH Timeout "+string(tc.kind))
			inv := r.seed("INV-SH-TIMEOUT")
			r.fake.queueConfirm(fakeMode{kind: fakeOutliveCtx})

			var ctx context.Context
			var cancel context.CancelFunc
			if tc.cancel {
				ctx, cancel = context.WithCancel(r.ctx)
				time.AfterFunc(300*time.Millisecond, cancel)
			} else {
				ctx, cancel = context.WithTimeout(r.ctx, 300*time.Millisecond)
			}
			defer cancel()
			_, err := r.chargeAs(ctx, tc.kind, inv.ID, "pm_card_1")
			var pe *PaymentError
			if !errors.As(err, &pe) || !pe.Unknown {
				t.Fatalf("err = %v, want an unclear outcome", err)
			}

			charged := r.fake.onlyPI()
			if charged.id == "" || charged.status != "succeeded" {
				t.Fatalf("setup: the confirm outliving its context should have charged one PaymentIntent, Stripe has %d", r.fake.countPIs())
			}
			got := r.get(inv.ID)
			if got.PaymentStatus != domain.PaymentUnknown || got.StripePaymentIntentID != charged.id || got.ChargeAttemptSeq != inv.ChargeAttemptSeq+1 {
				t.Errorf("after the call: %s with PI %q seq %d, want unknown on %q, seq %d (stamped before the confirm)",
					got.PaymentStatus, got.StripePaymentIntentID, got.ChargeAttemptSeq, charged.id, inv.ChargeAttemptSeq+1)
			}
			if n := len(r.attemptsOf(inv.ID)); n != 1 {
				t.Errorf("attempt rows = %d, want 1", n)
			}
			if r.hold(inv.ID) == nil {
				t.Fatal("the unclear charge released its hold")
			}

			r.ageHold(inv.ID, endedHoldAge)
			r.ageUpdated(inv.ID, 5*time.Minute)
			r.assertNoSecondCharge(inv.ID)
			r.runClean()
			r.assertPaidOnce(inv.ID, charged.id)
		})
	}
}

// The hosted page. A live hold refuses it. Once the hold has ended, the
// page opens if the charge never stamped the invoice: that charge can confirm
// nothing. If it stamped the invoice, the page refuses while the invoice is
// unknown, and once the unknown sweep finds the payment it refuses as paid.
func TestInterruptedCharge_HostedPage(t *testing.T) {
	r := newChargeRig(t, "SH Hosted")

	inv := r.seed("INV-SH-HOSTED")
	c, err := r.claim(autoCharge, inv.ID)
	if err != nil || !c.ok() {
		t.Fatalf("claim: %v", err)
	}
	if _, _, err := r.checkout.ClaimOpenAudited(r.ctx, r.tenantID, inv.ID, "USD", false, nil); !errors.Is(err, ErrChargeInFlight) {
		t.Fatalf("live hold: hosted claim err = %v, want ErrChargeInFlight", err)
	}
	r.ageHold(inv.ID, endedHoldAge) // the charger died before its stamp
	if _, _, err := r.checkout.ClaimOpenAudited(r.ctx, r.tenantID, inv.ID, "USD", false, nil); err != nil {
		t.Fatalf("ended hold, nothing stamped: hosted claim err = %v, want the page to open", err)
	}

	paid := r.seed("INV-SH-HOSTED-PAID")
	charged := r.crashAfterCharge(paid, autoCharge, "")
	r.ageHold(paid.ID, endedHoldAge)
	if _, _, err := r.checkout.ClaimOpenAudited(r.ctx, r.tenantID, paid.ID, "USD", false, nil); !errors.Is(err, ErrChargeInFlight) {
		t.Fatalf("ended hold on an unknown invoice: hosted claim err = %v, want ErrChargeInFlight (its charge may have taken the money)", err)
	}
	r.runClean()
	if got := r.get(paid.ID); got.Status != domain.InvoicePaid || got.StripePaymentIntentID != charged.id {
		t.Fatalf("after the sweep found the payment: %s with PI %q, want paid with %q", got.Status, got.StripePaymentIntentID, charged.id)
	}
	if _, _, err := r.checkout.ClaimOpenAudited(r.ctx, r.tenantID, paid.ID, "USD", false, nil); !errors.Is(err, ErrInvoiceNotPayable) {
		t.Fatalf("hosted claim on the paid invoice: err = %v, want ErrInvoiceNotPayable (the page shows paid)", err)
	}
}

// The process died before the create left, so no confirm was sent. While
// the hold is live nothing else charges the invoice. Once it has ended, the
// next claim takes it and moves the counter, with no call to Stripe, and that
// charge goes out under the next key: one payment in all.
func TestInterruptedCharge_NothingSent_NextClaimChargesOnceUnderTheNextKey(t *testing.T) {
	r := newChargeRig(t, "SH Crash Before Send")
	inv := r.seed("INV-SH-C2")
	r.fake.queue(fakeMode{kind: fakeCrashBeforeSend})
	if !crash(func() { _, _ = r.chargeAs(r.ctx, autoCharge, inv.ID, "pm_card_1") }) {
		t.Fatal("the charge did not reach the crash point")
	}
	r.assertNoSecondCharge(inv.ID)

	r.ageHold(inv.ID, endedHoldAge)
	if _, err := r.chargeAs(r.ctx, autoCharge, inv.ID, "pm_card_1"); err != nil {
		t.Fatalf("the charge after the hold ended: %v", err)
	}
	pi := r.fake.onlyPI()
	if want := ChargeIdempotencyKey(inv.ID, inv.ChargeAttemptSeq+1, ""); pi.key != want {
		t.Errorf("the new charge's key = %q, want %q (the claim moved the counter)", pi.key, want)
	}
	if n := r.fake.readCount(); n != 0 {
		t.Errorf("Stripe reads = %d, want 0: an ended hold is taken without asking Stripe", n)
	}
	r.assertPaidOnce(inv.ID, pi.id)
}

// What the unknown sweep does with each state the charge's PaymentIntent
// is in, after a crash that lost the confirm's answer. The invoice names the
// PaymentIntent, so the sweep reads it by id.
func TestInterruptedCharge_WhatTheUnknownSweepFinds(t *testing.T) {
	t.Run("processing: followed until it ends", func(t *testing.T) {
		r := newChargeRig(t, "SH Found Processing")
		inv := r.seed("INV-SH-PROC")
		pi := r.crashAfterCharge(inv, autoCharge, "processing")
		r.ageHold(inv.ID, endedHoldAge)
		r.runClean()
		got := r.get(inv.ID)
		if got.PaymentStatus != domain.PaymentUnknown || got.StripePaymentIntentID != pi.id || got.ProviderPaymentStatus != "processing" {
			t.Fatalf("after the sweep: %s with PI %q, Stripe status %q; want still unknown on %q with processing observed",
				got.PaymentStatus, got.StripePaymentIntentID, got.ProviderPaymentStatus, pi.id)
		}
		r.assertNoSecondCharge(inv.ID)
		r.fake.setStatus(pi.id, "succeeded")
		r.exec(`UPDATE invoices SET provider_synced_at = NULL WHERE id = $1`, inv.ID)
		r.runClean()
		if got := r.get(inv.ID); got.Status != domain.InvoicePaid || got.StripePaymentIntentID != pi.id {
			t.Fatalf("once it succeeded: %s on %q, want paid on %q", got.Status, got.StripePaymentIntentID, pi.id)
		}
		if n := r.fake.countPIs(); n != 1 {
			t.Errorf("PaymentIntents at Stripe = %d, want 1", n)
		}
	})

	t.Run("requires_action: canceled at Stripe and the hold cleared in one run", func(t *testing.T) {
		r := newChargeRig(t, "SH Found Requires Action")
		inv := r.seed("INV-SH-RA")
		pi := r.crashAfterCharge(inv, autoCharge, "requires_action")
		r.ageHold(inv.ID, endedHoldAge)
		r.runClean()
		if got := r.fake.pi(pi.id); got.status != "canceled" {
			t.Fatalf("PaymentIntent is %q at Stripe, want canceled (an off-session one never ends on its own)", got.status)
		}
		// The stamp, then the end: each moves the counter.
		got := r.get(inv.ID)
		if r.hold(inv.ID) != nil || got.ChargeAttemptSeq != inv.ChargeAttemptSeq+2 || got.PaymentStatus != domain.PaymentPending {
			t.Fatalf("after the run: hold %v, %s seq %d; want cleared, pending, seq %d (canceled, it can take nothing)",
				r.hold(inv.ID), got.PaymentStatus, got.ChargeAttemptSeq, inv.ChargeAttemptSeq+2)
		}
	})

	t.Run("declined, its answer lost: recorded as the decline it was", func(t *testing.T) {
		r := newChargeRig(t, "SH Found Declined")
		inv := r.seed("INV-SH-DECLINED")
		pi := r.crashAfterCharge(inv, autoCharge, "requires_payment_method")
		r.ageHold(inv.ID, endedHoldAge)
		r.runClean()
		// A bank said no, so it is a failed payment, as its
		// lost webhook would have recorded: the stamp, then the decline.
		got := r.get(inv.ID)
		if r.hold(inv.ID) != nil || got.ChargeAttemptSeq != inv.ChargeAttemptSeq+2 || got.PaymentStatus != domain.PaymentFailed || got.StripePaymentIntentID != pi.id {
			t.Fatalf("after the run: hold %v, %s on %q seq %d; want cleared, failed on %q, seq %d",
				r.hold(inv.ID), got.PaymentStatus, got.StripePaymentIntentID, got.ChargeAttemptSeq, pi.id, inv.ChargeAttemptSeq+2)
		}
		for _, a := range r.attemptsOf(inv.ID) {
			if a.StripePaymentIntentID == pi.id && a.Outcome != domain.ChargeAttemptFailed {
				t.Errorf("the attempt's row is %q, want failed", a.Outcome)
			}
		}
	})

	// A payment that succeeded pays the invoice, whichever of the sweep and
	// its webhook records it first. One refunded at Stripe before the sweep
	// read it is still that payment: the refund is recorded by its own
	// webhook as a refund made in Stripe (ADR-134). Counting it as no payment
	// charged the customer again, and depended on which of the two came first.
	t.Run("succeeded, then refunded in full at Stripe: still recorded as the payment, never charged again", func(t *testing.T) {
		r := newChargeRig(t, "SH Found Refunded")
		inv := r.seed("INV-SH-REFUNDED")
		pi := r.crashAfterCharge(inv, autoCharge, "")
		r.fake.refund(pi.id)
		r.ageHold(inv.ID, endedHoldAge)
		r.runClean()
		got := r.get(inv.ID)
		if got.Status != domain.InvoicePaid || got.PaymentStatus != domain.PaymentSucceeded || got.StripePaymentIntentID != pi.id {
			t.Fatalf("after the sweep: %s/%s on %q, want paid/succeeded on %s", got.Status, got.PaymentStatus, got.StripePaymentIntentID, pi.id)
		}
		if n := r.fake.countPIs(); n != 1 {
			t.Fatalf("PaymentIntents at Stripe = %d, want 1: the customer was charged again", n)
		}
	})
}

// A charger claims and stalls before sending. Its hold
// ends, and another charger's claim takes it and sends. When the first wakes,
// its re-check refuses, and it sends nothing.
func TestInterruptedCharge_StalledCharger_SendsNothing(t *testing.T) {
	t.Run("another owner took the invoice", func(t *testing.T) {
		r := newChargeRig(t, "SH Stalled")
		inv := r.seed("INV-SH-STALL")
		a, err := r.claim(autoCharge, inv.ID)
		if err != nil || !a.ok() {
			t.Fatalf("A's claim: %v", err)
		}
		snapshotA := r.get(inv.ID) // A read the invoice, then stalled

		r.ageHold(inv.ID, endedHoldAge)
		if _, err := r.chargeAs(r.ctx, collect, inv.ID, "pm_card_1"); err != nil {
			t.Fatalf("B's charge: %v", err)
		}
		bPI := r.fake.onlyPI()
		if want := ChargeIdempotencyKey(inv.ID, inv.ChargeAttemptSeq+1, ""); bPI.key != want {
			t.Errorf("B's key = %q, want %q (B's claim moved the counter past A's)", bPI.key, want)
		}

		_, err = r.chargeUnder(r.ctx, a, snapshotA, "pm_card_1")
		if !errors.Is(err, ErrPaymentTransient) {
			t.Errorf("A after waking: err = %v, want ErrPaymentTransient (it no longer holds the invoice)", err)
		}
		if n := r.fake.countPIs(); n != 1 {
			t.Fatalf("PaymentIntents at Stripe = %d, want 1: the stalled charger sent its stale request", n)
		}
		r.assertPaidOnce(inv.ID, bPI.id)
	})

	t.Run("a webhook settled the invoice during the stall", func(t *testing.T) {
		r := newChargeRig(t, "SH Stalled Settled")
		inv := r.seed("INV-SH-STALL-SETTLED")
		a, err := r.claim(autoCharge, inv.ID)
		if err != nil || !a.ok() {
			t.Fatalf("A's claim: %v", err)
		}
		snapshotA := r.get(inv.ID)
		// An older attempt's late success lands while A stalls, its hold
		// still live.
		if _, _, err := r.invoices.MarkPaidCardSettlementTransition(r.ctx, r.tenantID, inv.ID, "pi_older_attempt", time.Now().UTC(), 0, nil); err != nil {
			t.Fatal(err)
		}
		_, err = r.chargeUnder(r.ctx, a, snapshotA, "pm_card_1")
		if !errors.Is(err, ErrPaymentTransient) {
			t.Errorf("A after waking: err = %v, want ErrPaymentTransient (the invoice was settled meanwhile)", err)
		}
		if r.fake.creates != 0 {
			t.Fatalf("Stripe received %d creates: A charged an invoice already paid", r.fake.creates)
		}
	})
}

// A late release: A claims and stalls; its hold ends and B's claim takes
// it; B's result is lost (crash after Stripe charged). When A finally
// releases, B's hold must survive, and the unknown sweep later finds B's
// payment. One PaymentIntent.
func TestInterruptedCharge_LateRelease_KeepsTheOtherOwnersHold(t *testing.T) {
	r := newChargeRig(t, "SH Late Release")
	inv := r.seed("INV-SH-LATE")
	a, err := r.claim(autoCharge, inv.ID)
	if err != nil || !a.ok() {
		t.Fatalf("A's claim: %v", err)
	}
	r.ageHold(inv.ID, endedHoldAge)
	bPI := r.crashAfterCharge(r.get(inv.ID), collect, "")

	if err := r.release(a, inv.ID); err != nil {
		t.Fatalf("A's release: %v", err)
	}
	if r.hold(inv.ID) == nil {
		t.Fatal("A's late release erased B's live hold: void and offline payment would go through while B's charge may be confirming")
	}
	r.ageHold(inv.ID, endedHoldAge)
	r.assertNoSecondCharge(inv.ID)
	r.runClean()
	r.assertPaidOnce(inv.ID, bPI.id)
}

// Stripe will not answer: not connected for this mode, or the key
// rejected. The invoice stays unknown on its PaymentIntent, so nothing charges
// it. Once Stripe answers, the payment it took settles the invoice. (Void and
// offline payment are its exits meanwhile: unclear_charge_exits_*.)
func TestInterruptedCharge_StripeCannotAnswer(t *testing.T) {
	connected := func(on bool) func(f *fakeStripe, _ string) {
		return func(f *fakeStripe, _ string) {
			f.mu.Lock()
			f.notConfigured = !on
			f.mu.Unlock()
		}
	}
	for _, tc := range []struct {
		name        string
		break_, fix func(f *fakeStripe, stripeCustomer string)
	}{
		{"Stripe not connected", connected(false), connected(true)},
		{"key rejected", func(f *fakeStripe, c string) { f.setCustomer(c, "auth") }, func(f *fakeStripe, c string) { f.setCustomer(c, "") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newChargeRig(t, "SH Cannot Answer")
			inv := r.seed("INV-SH-CANNOT")
			charged := r.crashAfterCharge(inv, autoCharge, "")
			tc.break_(r.fake, stripeCustomerOf(inv))
			r.ageHold(inv.ID, endedHoldAge)

			_ = r.run()
			got := r.get(inv.ID)
			if got.PaymentStatus != domain.PaymentUnknown || got.StripePaymentIntentID != charged.id {
				t.Fatalf("after a check Stripe would not answer: %s on %q; want still unknown on %q (a failed read is never 'nothing')",
					got.PaymentStatus, got.StripePaymentIntentID, charged.id)
			}
			if got.ProviderSyncedAt == nil {
				t.Error("the check was not stamped (provider_synced_at), so it rotates nowhere")
			}
			r.assertNoSecondCharge(inv.ID)

			// Stripe answers again: the payment it took settles the invoice.
			tc.fix(r.fake, stripeCustomerOf(inv))
			r.ageUpdated(inv.ID, 5*time.Minute)
			r.exec(`UPDATE invoices SET provider_synced_at = NULL WHERE id = $1`, inv.ID)
			r.runClean()
			r.assertPaidOnce(inv.ID, charged.id)
		})
	}
}

// A read that fails is a failed check, never "nothing at Stripe": the
// invoice stays unknown on its PaymentIntent and the row is stamped. And
// failing rows rotate: 25 failing plus one that resolves, at limit 20, resolve
// within two runs.
func TestInterruptedCharge_ReadFails_StaysUnknownAndRotates(t *testing.T) {
	r := newChargeRig(t, "SH Page Error")
	inv := r.seed("INV-SH-PAGE")
	charged := r.crashAfterCharge(inv, autoCharge, "")
	r.fake.setCustomer(stripeCustomerOf(inv), "fail")
	r.ageHold(inv.ID, endedHoldAge)
	_ = r.run()
	got := r.get(inv.ID)
	if got.PaymentStatus != domain.PaymentUnknown || got.StripePaymentIntentID != charged.id {
		t.Fatalf("after a failed read: %s on %q; want still unknown on %q (a failed read is never 'nothing')",
			got.PaymentStatus, got.StripePaymentIntentID, charged.id)
	}
	if got.ProviderSyncedAt == nil {
		t.Error("the failed check was not stamped (provider_synced_at)")
	}
	r.assertNoSecondCharge(inv.ID)

	rot := newChargeRig(t, "SH Rotation")
	for i := 0; i < 25; i++ {
		failing := rot.seed(fmt.Sprintf("INV-SH-ROT-F%02d", i))
		rot.crashAfterCharge(failing, autoCharge, "")
		rot.fake.setCustomer(stripeCustomerOf(failing), "fail")
		rot.ageHold(failing.ID, 30*time.Minute) // older: ahead of the good row
	}
	good := rot.seed("INV-SH-ROT-GOOD")
	rot.crashAfterCharge(good, autoCharge, "")
	rot.ageHold(good.ID, endedHoldAge)
	for i := 0; i < 2 && rot.get(good.ID).Status != domain.InvoicePaid; i++ {
		_, _ = rot.rec.Run(rot.ctx, 20)
	}
	if rot.get(good.ID).Status != domain.InvoicePaid {
		t.Fatal("a resolvable unclear charge was not reached within two runs: failing rows pinned the head of the queue")
	}
}

// Concurrency, on real Postgres with goroutines.
func TestInterruptedCharge_Concurrency(t *testing.T) {
	t.Run("every initiator races an invoice whose charge may have taken money: none charges", func(t *testing.T) {
		r := newChargeRig(t, "SH Race Claims")
		inv := r.seed("INV-SH-RACE-CLAIMS")
		r.crashAfterCharge(inv, autoCharge, "")
		r.ageHold(inv.ID, endedHoldAge)

		var wg sync.WaitGroup
		start := make(chan struct{})
		kinds := []chargeKind{autoCharge, collect, autoCharge, collect}
		errs := make([]error, len(kinds)+2)
		for i, k := range kinds {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[i] = r.chargeAs(r.ctx, k, inv.ID, "pm_card_changed")
			}()
		}
		for i := len(kinds); i < len(errs); i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, _, errs[i] = r.checkout.ClaimOpenAudited(r.ctx, r.tenantID, inv.ID, "USD", false, nil)
			}()
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if i < len(kinds) && !errors.Is(err, errNotClaimed) {
				t.Errorf("%s: err = %v, want its claim refused", kinds[i], err)
			}
			if i >= len(kinds) && !errors.Is(err, ErrChargeInFlight) {
				t.Errorf("hosted claim: err = %v, want ErrChargeInFlight", err)
			}
		}
		if n := r.fake.countPIs(); n != 1 {
			t.Fatalf("PaymentIntents at Stripe = %d, want 1", n)
		}
	})

	// The charge died before it sent anything, and its hold has ended. Four
	// claims race for that hold: the row lock lets one take it, and the
	// others find its live hold, or the invoice paid. One charge, under the
	// key after the dead charge's.
	t.Run("claims race for an ended hold: exactly one charge, under the next key", func(t *testing.T) {
		r := newChargeRig(t, "SH Race Ended Hold")
		inv := r.seed("INV-SH-RACE-ENDED")
		r.fake.queue(fakeMode{kind: fakeCrashBeforeSend})
		crash(func() { _, _ = r.chargeAs(r.ctx, autoCharge, inv.ID, "pm_card_1") })
		r.ageHold(inv.ID, endedHoldAge)

		var wg sync.WaitGroup
		start := make(chan struct{})
		for _, k := range []chargeKind{autoCharge, collect, autoCharge, collect} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, _ = r.chargeAs(r.ctx, k, inv.ID, "pm_card_1")
			}()
		}
		close(start)
		wg.Wait()
		pi := r.fake.onlyPI()
		if pi.id == "" {
			t.Fatalf("PaymentIntents at Stripe = %d, want exactly 1", r.fake.countPIs())
		}
		if want := ChargeIdempotencyKey(inv.ID, inv.ChargeAttemptSeq+1, ""); pi.key != want {
			t.Errorf("the one charge used key %q, want %q (the counter moved once, by the claim that took the hold)", pi.key, want)
		}
		r.assertPaidOnce(inv.ID, pi.id)
	})

	t.Run("a webhook settles the payment during the unknown sweep's read: one paid transition", func(t *testing.T) {
		r := newChargeRig(t, "SH Race Webhook")
		inv := r.seed("INV-SH-RACE-WEBHOOK")
		charged := r.crashAfterCharge(inv, autoCharge, "")
		var webhookErr error
		var wg sync.WaitGroup
		r.fake.beforeRead = func() {
			wg.Add(1)
			go func() {
				defer wg.Done()
				amt := rigDue
				webhookErr = r.stripe.HandleWebhook(r.ctx, r.tenantID, domain.StripeWebhookEvent{
					StripeEventID: "evt_" + charged.id, EventType: "payment_intent.succeeded", ObjectType: "payment_intent",
					InvoiceID: inv.ID, PaymentIntentID: charged.id, PaymentStatus: "succeeded",
					AmountCents: &amt, Currency: "usd", Payload: map[string]any{},
					ReceivedAt: time.Now().UTC(), OccurredAt: time.Now().UTC(),
				})
			}()
		}
		r.ageHold(inv.ID, endedHoldAge)
		_ = r.run()
		wg.Wait()
		if webhookErr != nil {
			t.Fatalf("webhook: %v", webhookErr)
		}
		r.fake.beforeRead = nil
		r.assertPaidOnce(inv.ID, charged.id)
	})
}

// The charge's payment still processing on a voided invoice is followed
// until it ends: the invoice stays unknown on it, the unknown sweep keeps
// reading it, and when it succeeds (its webhook lost) the money is flagged
// to refund. The void clears the ended hold: nothing will charge a voided
// invoice.
func TestInterruptedCharge_ProcessingOnAVoidedInvoice_FollowedUntilItEnds(t *testing.T) {
	r := newChargeRig(t, "SH Processing Voided")
	inv := r.seed("INV-SH-PROC-VOID")
	pi := r.crashAfterCharge(inv, autoCharge, "processing")
	r.ageHold(inv.ID, endedHoldAge)
	if _, err := r.invSvc.Void(r.ctx, r.tenantID, inv.ID); err != nil {
		t.Fatalf("void of an unclear charge: %v", err)
	}
	if h := r.hold(inv.ID); h != nil {
		t.Errorf("the void left the hold set (%v)", *h)
	}
	r.ageUpdated(inv.ID, 5*time.Minute)
	r.runClean()
	if got := r.get(inv.ID); got.PaymentStatus != domain.PaymentUnknown || got.StripePaymentIntentID != pi.id || got.ProviderPaymentStatus != "processing" {
		t.Fatalf("while it processes: %s on %q, Stripe status %q; want still unknown on %q with processing observed",
			got.PaymentStatus, got.StripePaymentIntentID, got.ProviderPaymentStatus, pi.id)
	}

	r.fake.setStatus(pi.id, "succeeded") // days later; its webhook is lost
	r.exec(`UPDATE invoices SET provider_synced_at = NULL WHERE id = $1`, inv.ID)
	r.runClean()
	got := r.get(inv.ID)
	if got.Status != domain.InvoiceVoided || got.PaymentAnomalyKind != domain.EventPaymentReceivedOnVoidedInvoice {
		t.Fatalf("after it succeeded: %s, anomaly %q; want voided with %s", got.Status, got.PaymentAnomalyKind, domain.EventPaymentReceivedOnVoidedInvoice)
	}
}

// Stripe hangs on the create until the caller's deadline ends, as in an
// outage. Nothing was charged and nothing is held: the invoice stays pending,
// and the next charge pays it once.
func TestInterruptedCharge_CreateHangs_LeavesTheInvoiceFree(t *testing.T) {
	r := newChargeRig(t, "SH Create Hangs")
	inv := r.seed("INV-SH-HANG")
	r.fake.queue(fakeMode{kind: fakeHang})

	ctx, cancel := context.WithTimeout(r.ctx, 300*time.Millisecond)
	defer cancel()
	if _, err := r.chargeAs(ctx, autoCharge, inv.ID, "pm_card_1"); !errors.Is(err, domain.ErrChargeNotConfirmed) {
		t.Fatalf("err = %v, want domain.ErrChargeNotConfirmed", err)
	}
	if got := r.get(inv.ID); got.PaymentStatus != domain.PaymentPending || r.hold(inv.ID) != nil {
		t.Fatalf("after the hang: %s, hold %v; want pending and no hold", got.PaymentStatus, r.hold(inv.ID))
	}

	paid, err := r.chargeAs(r.ctx, autoCharge, inv.ID, "pm_card_1")
	if err != nil {
		t.Fatalf("the next charge: %v", err)
	}
	r.assertPaidOnce(inv.ID, paid.StripePaymentIntentID)
}
