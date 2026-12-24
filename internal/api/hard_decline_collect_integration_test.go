package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/email"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/payment"
	"github.com/gethardcount/hardcount/internal/paymentmethods"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// scriptedCharges is the Stripe side of the charge path: each charge (its
// create) records which card and amount it was asked to charge, and its
// confirm takes that charge's scripted answer. A charge beyond the script is
// still recorded, then refused, so "no further charge" assertions can fail.
type scriptedCharges struct {
	answers []scriptedCharge
	charged []string // PaymentMethodID of every charge Stripe received
	amounts []int64  // and its amount
}

type scriptedCharge struct {
	pi  string
	err error // a *payment.PaymentError for a decline; nil = succeeded
}

func (s *scriptedCharges) CreateUnconfirmedPaymentIntent(_ context.Context, p payment.PaymentIntentParams) (payment.PaymentIntentResult, error) {
	s.charged = append(s.charged, p.PaymentMethodID)
	s.amounts = append(s.amounts, p.AmountCents)
	if len(s.charged) > len(s.answers) {
		return payment.PaymentIntentResult{}, errors.New("scriptedCharges: unexpected charge")
	}
	// The PaymentIntent this charge's answer is about: its pi, or the one its
	// decline names.
	a := s.answers[len(s.charged)-1]
	id := a.pi
	var pe *payment.PaymentError
	if id == "" && errors.As(a.err, &pe) {
		id = pe.PaymentIntentID
	}
	return payment.PaymentIntentResult{ID: id, Status: "requires_confirmation"}, nil
}

func (s *scriptedCharges) ConfirmPaymentIntent(context.Context, string, payment.PaymentIntentParams) (payment.PaymentIntentResult, error) {
	a := s.answers[len(s.charged)-1]
	if a.err != nil {
		return payment.PaymentIntentResult{}, a.err
	}
	return payment.PaymentIntentResult{ID: a.pi, Status: "succeeded"}, nil
}
func (s *scriptedCharges) CancelPaymentIntent(context.Context, string) error { return nil }
func (s *scriptedCharges) GetPaymentIntent(_ context.Context, id string) (payment.PaymentIntentResult, error) {
	return payment.PaymentIntentResult{ID: id, Status: "requires_payment_method"}, nil
}

// stripeDeclined is the PaymentError classifyStripeError makes of Stripe's
// 402 card_error for this decline code (the payment package's
// TestChargeDecline_RecordsDeclineCodeAndCard decodes the real JSON body
// through stripe-go to prove that shape).
func stripeDeclined(pi, code, message string) error {
	return &payment.PaymentError{Message: message, DeclineCode: code, PaymentIntentID: pi, Card: true, CardMessage: message}
}

type hardDeclineRig struct {
	t         *testing.T
	db        *postgres.DB
	ctx       context.Context
	tenantID  string
	customers *customer.PostgresStore
	invoices  *invoice.PostgresStore
	pmSvc     *paymentmethods.Service
	pmStripe  *pmCardStripe
	cards     *latestCardFetcher
	charges   *scriptedCharges
	charger   *payment.Stripe
	setups    *compositePaymentSetupStore
	invSvc    *invoice.Service
}

func newHardDeclineRig(t *testing.T, name string) *hardDeclineRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(postgres.WithLivemode(context.Background(), false), 60*time.Second)
	t.Cleanup(cancel)
	r := &hardDeclineRig{t: t, db: db, ctx: ctx, tenantID: testutil.CreateTestTenant(t, db, name)}
	r.customers = customer.NewPostgresStore(db)
	r.invoices = invoice.NewPostgresStore(db)
	r.pmStripe = &pmCardStripe{}
	r.pmSvc = paymentmethods.NewService(paymentmethods.NewPostgresStore(db), r.pmStripe, nil)
	r.setups = &compositePaymentSetupStore{customers: r.customers, pms: r.pmSvc}
	r.charges = &scriptedCharges{}
	// Production wiring (router.go).
	r.charger = payment.NewStripe(r.charges, r.invoices, payment.NewPostgresWebhookStore(db), r.setups)
	// The card-saving webhooks, wired as router.go does: setup_intent.succeeded
	// and checkout.session.completed attach through the payment-methods
	// service; a SetupIntent with no Hardcount metadata is matched by its Stripe
	// customer.
	r.cards = &latestCardFetcher{}
	r.charger.SetCardFetcher(r.cards)
	r.charger.SetPaymentMethodAttacher(r.pmSvc)
	r.charger.SetCustomerResolver(&stripeCustomerResolverAdapter{customers: r.customers})
	r.invSvc = testparts.Fill(invoice.NewService(r.invoices, nil, tenant.NewSettingsStore(db)))
	r.invSvc.SetPaymentMethodReader(r.setups)
	r.invSvc.SetCardRefusalReader(r.invoices)
	return r
}

// customerWithCard creates a customer with a Stripe customer and one card,
// which becomes the default (the first card always does).
func (r *hardDeclineRig) customerWithCard(key, pm string) string {
	r.t.Helper()
	c, err := r.customers.Create(r.ctx, r.tenantID, domain.Customer{ExternalID: "ext_" + key, DisplayName: key, Email: key + "@acme.test"})
	if err != nil {
		r.t.Fatalf("create customer: %v", err)
	}
	if err := r.customers.SetStripeCustomerID(r.ctx, r.tenantID, c.ID, "cus_stripe_"+key); err != nil {
		r.t.Fatalf("stripe customer id: %v", err)
	}
	r.addCard(c.ID, pm)
	return c.ID
}

// addCard records a card by the store's default rule, as every attach that
// is not a Hardcount setup flow does (a hosted-page payment, a SetupIntent Hardcount
// did not create): the first card, or one replacing a default the bank
// refused for good, becomes the default; any other is added beside.
func (r *hardDeclineRig) addCard(custID, pm string) paymentmethods.PaymentMethod {
	r.t.Helper()
	r.pmStripe.last4, r.pmStripe.fingerprint = "4242", "fp_"+pm
	got, err := r.pmSvc.AttachFromSetupIntent(r.ctx, r.tenantID, custID, pm, false)
	if err != nil {
		r.t.Fatalf("attach card %s: %v", pm, err)
	}
	return got
}

// setupIntentSucceeded delivers Stripe's setup_intent.succeeded for a card
// saved on the Stripe customer to the real webhook handler. metadata is the
// SetupIntent's own: a Hardcount setup session stamps hardcount_customer_id (and the
// flow's hardcount_purpose); nil is a SetupIntent Hardcount did not create.
func (r *hardDeclineRig) setupIntentSucceeded(evtID, stripeCustomerID, pm string, metadata map[string]string) {
	r.t.Helper()
	if metadata == nil {
		metadata = map[string]string{}
	}
	r.pmStripe.last4, r.pmStripe.fingerprint = "4242", "fp_"+pm
	body, _ := json.Marshal(map[string]any{"id": evtID, "object": "event", "type": "setup_intent.succeeded",
		"data": map[string]any{"object": map[string]any{
			"id": "seti_" + evtID, "object": "setup_intent", "status": "succeeded",
			"payment_method": pm, "customer": stripeCustomerID, "metadata": metadata,
		}}})
	if err := r.charger.HandleWebhook(r.ctx, r.tenantID, domain.StripeWebhookEvent{
		StripeEventID: evtID, EventType: "setup_intent.succeeded", Payload: map[string]any{"raw": string(body)},
	}); err != nil {
		r.t.Fatalf("setup_intent.succeeded %s: %v", evtID, err)
	}
}

// hostedPayCompleted delivers checkout.session.completed for a hosted-page
// payment that saved pm on the Stripe customer (setup_future_usage, ADR-021).
func (r *hardDeclineRig) hostedPayCompleted(evtID, custID, stripeCustomerID, pm string) {
	r.t.Helper()
	r.cards.card = payment.CardDetails{PaymentMethodID: pm, Brand: "visa", Last4: "4242", ExpMonth: 12, ExpYear: 2034}
	r.pmStripe.last4, r.pmStripe.fingerprint = "4242", "fp_"+pm
	body, _ := json.Marshal(map[string]any{"id": evtID, "type": "checkout.session.completed", "data": map[string]any{"object": map[string]any{
		"id": "cs_" + evtID, "mode": "payment", "customer": stripeCustomerID,
		"metadata": map[string]string{"hardcount_customer_id": custID, "hardcount_purpose": payment.PurposeHostedInvoicePay},
	}}})
	if err := r.charger.HandleWebhook(r.ctx, r.tenantID, domain.StripeWebhookEvent{
		StripeEventID: evtID, EventType: "checkout.session.completed", Payload: map[string]any{"raw": string(body)},
	}); err != nil {
		r.t.Fatalf("checkout.session.completed %s: %v", evtID, err)
	}
}

// chargeAsCycle charges the invoice the way the cycle's collector does: under
// its own claim (ADR-127: a charge sends nothing without one).
func (r *hardDeclineRig) chargeAsCycle(inv domain.Invoice, stripeCustomerID, pm string) (domain.Invoice, error) {
	r.t.Helper()
	hold, err := r.invoices.ClaimManualCollect(r.ctx, r.tenantID, inv.ID)
	if err != nil || !hold.Held() {
		r.t.Fatalf("claim: held=%v err=%v", hold.Held(), err)
	}
	return r.charger.ChargeInvoice(r.ctx, r.tenantID, inv, hold, stripeCustomerID, pm)
}

// collect presses Collect payment on the invoice, through the real handler:
// it reads the customer's default card, skips one the bank refused for good
// on this invoice, and charges the rest. It returns the HTTP status and body.
func (r *hardDeclineRig) collect(invID string) (int, string) {
	r.t.Helper()
	h := testparts.Fill(invoice.NewHandler(r.invSvc, nil, nil, invoice.HandlerDeps{Charger: r.charger, PaymentSetups: r.setups}))
	req := httptest.NewRequest(http.MethodPost, "/"+invID+"/collect", nil)
	req = req.WithContext(auth.WithTenantID(r.ctx, r.tenantID))
	rec := httptest.NewRecorder()
	h.Routes().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// collectRefusesTheCard checks Collect answers 409 card_refused, charging
// nothing.
func (r *hardDeclineRig) collectRefusesTheCard(invID string) {
	r.t.Helper()
	before := len(r.charges.charged)
	if code, body := r.collect(invID); code != http.StatusConflict || !strings.Contains(body, `"code":"card_refused"`) {
		r.t.Fatalf("collect: %d %s, want 409 card_refused", code, body)
	}
	if len(r.charges.charged) != before {
		r.t.Fatalf("Stripe charges %v, want none from the refused Collect", r.charges.charged)
	}
}

// collectPays checks Collect answers 200 and the invoice is paid.
func (r *hardDeclineRig) collectPays(invID string) {
	r.t.Helper()
	if code, body := r.collect(invID); code != http.StatusOK {
		r.t.Fatalf("collect: %d %s, want 200", code, body)
	}
	if got := r.invoice(invID); got.Status != domain.InvoicePaid {
		r.t.Errorf("invoice %s after Collect, want paid", got.Status)
	}
}

// holdAt is the invoice's charge hold, or nil when none is set.
func (r *hardDeclineRig) holdAt(id string) *time.Time {
	r.t.Helper()
	tx, err := r.db.BeginTx(r.ctx, postgres.TxBypass, "")
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var at sql.NullTime
	if err := tx.QueryRowContext(r.ctx, `SELECT auto_charge_claimed_until FROM invoices WHERE id = $1`, id).Scan(&at); err != nil {
		r.t.Fatalf("read hold: %v", err)
	}
	if !at.Valid {
		return nil
	}
	return &at.Time
}

func (r *hardDeclineRig) finalizedInvoice(custID, num string) domain.Invoice {
	r.t.Helper()
	inv, err := testutil.CreateInvoice(r.ctx, r.invoices, r.tenantID, domain.Invoice{
		CustomerID: custID, InvoiceNumber: num, Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending,
		Currency: "USD", SubtotalCents: 5000, TotalAmountCents: 5000, AmountDueCents: 5000,
		BillingPeriodStart: time.Now().UTC().Add(-30 * 24 * time.Hour), BillingPeriodEnd: time.Now().UTC(),
	}, nil)
	if err != nil {
		r.t.Fatalf("create invoice: %v", err)
	}
	return inv
}

func (r *hardDeclineRig) attentionCode(invID string) string {
	r.t.Helper()
	inv, err := r.invSvc.Get(r.ctx, r.tenantID, invID)
	if err != nil {
		r.t.Fatalf("get invoice: %v", err)
	}
	if inv.Attention == nil {
		return ""
	}
	return inv.Attention.Code
}

// assertOnlyDefault checks that the customer has exactly one active default
// card, and that it is wantPM.
func (r *hardDeclineRig) assertOnlyDefault(custID, wantPM string) {
	r.t.Helper()
	pms, err := r.pmSvc.List(r.ctx, r.tenantID, custID)
	if err != nil {
		r.t.Fatalf("list cards: %v", err)
	}
	var defaults []string
	for _, pm := range pms {
		if pm.IsDefault && pm.DetachedAt == nil {
			defaults = append(defaults, pm.StripePaymentMethodID)
		}
	}
	if len(defaults) != 1 || defaults[0] != wantPM {
		r.t.Fatalf("default cards = %v, want exactly [%s]", defaults, wantPM)
	}
}

func (r *hardDeclineRig) invoice(id string) domain.Invoice {
	r.t.Helper()
	inv, err := r.invoices.Get(r.ctx, r.tenantID, id)
	if err != nil {
		r.t.Fatalf("get invoice: %v", err)
	}
	return inv
}

// #966, real Postgres and production wiring: the cycle charge's card is
// reported lost. The decline lands on the attempt row with the card; Collect
// payment then charges nothing while that card is the default. The customer
// then saves a new card through the update link: because the bank refused the
// default for good, the new card replaces it as the default (ADR-126; review
// of #1225 — before, it was added beside the refused card, and Collect still
// skipped although the customer had done what they were asked). The notice
// returns to an ordinary decline and Collect charges the new card.
func TestHardDecline_CollectSkipsTheRefusedCardUntilANewCardArrives_RealStore(t *testing.T) {
	r := newHardDeclineRig(t, "Hard Decline Collect")
	custID := r.customerWithCard("lost", "pm_lost")
	inv := r.finalizedInvoice(custID, "INV-HD-1")
	r.charges.answers = []scriptedCharge{
		{err: stripeDeclined("pi_lost_1", "lost_card", "Your card was declined.")},
		{pi: "pi_paid"},
	}

	// The cycle charge: Stripe refuses the card as lost.
	if _, err := r.chargeAsCycle(inv, "cus_stripe_lost", "pm_lost"); err == nil {
		t.Fatal("the lost-card charge returned no error")
	}
	if got := r.invoice(inv.ID); got.PaymentStatus != domain.PaymentFailed || got.StripePaymentIntentID != "pi_lost_1" {
		t.Fatalf("after the decline: %s / %q, want failed / pi_lost_1", got.PaymentStatus, got.StripePaymentIntentID)
	}
	attempts, err := r.invoices.ListChargeAttemptsByInvoice(r.ctx, r.tenantID, inv.ID)
	if err != nil {
		t.Fatalf("list attempts: %v", err)
	}
	if len(attempts) != 1 || attempts[0].DeclineCode != "lost_card" || attempts[0].StripePaymentMethodID != "pm_lost" {
		t.Fatalf("attempt rows = %+v, want one with decline lost_card on pm_lost", attempts)
	}
	if code := r.attentionCode(inv.ID); code != "payment.card_refused" {
		t.Errorf("attention %q, want payment.card_refused", code)
	}

	// Collect skips the refused card. Twice in a row: the first refusal must
	// release the charge hold, or the second would answer payment_in_flight
	// instead.
	for i := 1; i <= 2; i++ {
		r.collectRefusesTheCard(inv.ID)
	}

	// The customer saves a new card through the update link. The bank
	// refused the default for good, so the new card becomes the default
	// with no operator step: the notice returns to an ordinary decline
	// (Collect is useful again), and Collect charges the new card.
	fresh := r.addCard(custID, "pm_new")
	if !fresh.IsDefault {
		t.Fatal("the new card was added beside the refused default; it must replace it as the default")
	}
	r.assertOnlyDefault(custID, "pm_new")
	// The hard decline is recorded on the old card only: it does not block
	// the new one.
	if code, err := r.invoices.RetryBlockingDecline(r.ctx, r.tenantID, inv.ID, "pm_new"); err != nil || code != "" {
		t.Fatalf("RetryBlockingDecline(pm_new) = %q, %v; want none — the refusal was on pm_lost", code, err)
	}
	if code := r.attentionCode(inv.ID); code != "payment.declined" {
		t.Errorf("attention after the card was replaced: %q, want payment.declined", code)
	}
	r.collectPays(inv.ID)
	if want := []string{"pm_lost", "pm_new"}; len(r.charges.charged) != 2 || r.charges.charged[1] != "pm_new" {
		t.Fatalf("Stripe charges %v, want %v", r.charges.charged, want)
	}
}

// Control: an ordinary decline does not stop Collect payment from charging
// the same card. A card saved by a path that is not a Hardcount setup flow is
// added beside the working default and does not change which card Collect
// charges: a hosted-page payment's card (checkout.session.completed, which
// takes the newest card on the Stripe customer as a guess) and a SetupIntent
// Hardcount did not create (no hardcount metadata, matched by its Stripe customer).
func TestHardDecline_OrdinaryDeclineIsCollectedOnTheSameCard_RealStore(t *testing.T) {
	r := newHardDeclineRig(t, "Ordinary Decline Collect")
	custID := r.customerWithCard("nsf", "pm_nsf")
	inv := r.finalizedInvoice(custID, "INV-HD-2")
	r.charges.answers = []scriptedCharge{
		{err: stripeDeclined("pi_nsf_1", "insufficient_funds", "Your card has insufficient funds.")},
		{err: stripeDeclined("pi_nsf_2", "insufficient_funds", "Your card has insufficient funds.")},
	}

	_, _ = r.chargeAsCycle(inv, "cus_stripe_nsf", "pm_nsf")
	if code := r.attentionCode(inv.ID); code != "payment.declined" {
		t.Errorf("attention %q, want payment.declined", code)
	}
	r.hostedPayCompleted("evt_nsf_hosted", custID, "cus_stripe_nsf", "pm_hosted")
	r.assertOnlyDefault(custID, "pm_nsf")
	r.setupIntentSucceeded("evt_nsf_foreign", "cus_stripe_nsf", "pm_foreign", nil)
	r.assertOnlyDefault(custID, "pm_nsf")
	if pms, err := r.pmSvc.List(r.ctx, r.tenantID, custID); err != nil || len(pms) != 3 {
		t.Fatalf("cards on file = %d (%v), want 3: the default and the two saved beside it", len(pms), err)
	}

	if code, body := r.collect(inv.ID); code == http.StatusOK {
		t.Fatalf("collect: %d %s, want the decline", code, body)
	}
	if len(r.charges.charged) != 2 || r.charges.charged[1] != "pm_nsf" {
		t.Errorf("Stripe charges %v, want the same card charged again", r.charges.charged)
	}
	if got := r.invoice(inv.ID); got.StripePaymentIntentID != "pi_nsf_2" {
		t.Errorf("invoice on %q, want the second decline's pi_nsf_2", got.StripePaymentIntentID)
	}
	if code := r.attentionCode(inv.ID); code != "payment.declined" {
		t.Errorf("attention %q, want payment.declined: an ordinary decline does not ask for a new card", code)
	}
}

// E2/H3 (Stripe sandbox walk, 2026-10-22): after an ordinary decline the
// customer, or the operator for them, saves a new card through a Hardcount setup
// flow. That card becomes the default (ADR-021, amended), as the success
// page promises, and Collect payment charges it. Before, it sat beside the
// declining card, and every charge went to the old card again. Driven through
// the real setup_intent.succeeded handler, once per setup flow: the
// operator's Add payment method link, and two sessions made before the
// upgrade and finished after: one from the removed card-update link and one
// with no purpose (from the removed POST /v1/checkout/setup).
func TestSetupLinkCard_AfterOrdinaryDecline_CollectChargesIt_RealStore(t *testing.T) {
	for _, purpose := range []string{"portal_add_payment_method", "payment_update_token", ""} {
		name := purpose
		if name == "" {
			name = "legacy_no_purpose"
		}
		t.Run(name, func(t *testing.T) {
			r := newHardDeclineRig(t, "Setup Link Card "+name)
			custID := r.customerWithCard("e2", "pm_0341")
			inv := r.finalizedInvoice(custID, "INV-E2-1")
			r.charges.answers = []scriptedCharge{
				{err: stripeDeclined("pi_e2_1", "generic_decline", "Your card was declined.")},
				{pi: "pi_e2_paid"},
			}
			if _, err := r.chargeAsCycle(inv, "cus_stripe_e2", "pm_0341"); err == nil {
				t.Fatal("the declined charge returned no error")
			}
			if code := r.attentionCode(inv.ID); code != "payment.declined" {
				t.Errorf("attention %q, want payment.declined", code)
			}

			meta := map[string]string{"hardcount_customer_id": custID, "hardcount_tenant_id": r.tenantID}
			if purpose != "" {
				meta["hardcount_purpose"] = purpose
			}
			r.setupIntentSucceeded("evt_e2_"+name, "cus_stripe_e2", "pm_4242", meta)
			r.assertOnlyDefault(custID, "pm_4242")

			r.collectPays(inv.ID)
			if len(r.charges.charged) != 2 || r.charges.charged[1] != "pm_4242" {
				t.Fatalf("Stripe charges %v, want Collect to charge pm_4242", r.charges.charged)
			}
		})
	}
}

// The decline reaches Hardcount only through the payment_intent.payment_failed
// webhook (the charge call's own report was lost). The webhook puts the
// decline code and card on record just the same, so Collect payment still
// skips the card, and a Collect that itself draws a hard decline shows the
// "use a different card" notice.
func TestHardDecline_WebhookReportStopsCollect_RealStore(t *testing.T) {
	r := newHardDeclineRig(t, "Hard Decline Webhook")
	custID := r.customerWithCard("stolen", "pm_stolen")
	inv := r.finalizedInvoice(custID, "INV-HD-3")

	body := `{"id": "evt_hd_3", "object": "event", "type": "payment_intent.payment_failed",
	  "data": {"object": {"id": "pi_stolen_1", "object": "payment_intent", "amount": 5000, "currency": "usd",
	    "last_payment_error": {"code": "card_declined", "decline_code": "stolen_card", "message": "Your card was declined.",
	      "payment_method": {"id": "pm_stolen", "object": "payment_method", "type": "card"}, "type": "card_error"},
	    "metadata": {"hardcount_invoice_id": "` + inv.ID + `", "hardcount_tenant_id": "` + r.tenantID + `"},
	    "payment_method": null, "status": "requires_payment_method"}}}`
	if err := r.charger.HandleWebhook(r.ctx, r.tenantID, domain.StripeWebhookEvent{
		StripeEventID: "evt_hd_3", EventType: "payment_intent.payment_failed", PaymentIntentID: "pi_stolen_1",
		InvoiceID: inv.ID, FailureMessage: "Your card was declined.", Payload: map[string]any{"raw": body},
	}); err != nil {
		t.Fatalf("webhook: %v", err)
	}
	if code, err := r.invoices.RetryBlockingDecline(r.ctx, r.tenantID, inv.ID, "pm_stolen"); err != nil || code != "stolen_card" {
		t.Fatalf("RetryBlockingDecline = %q, %v, want stolen_card", code, err)
	}
	r.collectRefusesTheCard(inv.ID)

	// A second card arrives and replaces the refused default by itself. The
	// bank refuses it too (picked up): the notice asks for a new card, and
	// the next Collect skips that card as well.
	if second := r.addCard(custID, "pm_second"); !second.IsDefault {
		t.Fatal("the second card did not replace the refused default")
	}
	r.charges.answers = []scriptedCharge{{err: stripeDeclined("pi_pickup_1", "pickup_card", "Your card was declined.")}}
	if code, body := r.collect(inv.ID); code == http.StatusOK {
		t.Fatalf("collect on the second card: %d %s, want the pickup_card decline", code, body)
	}
	if code := r.attentionCode(inv.ID); code != "payment.card_refused" {
		t.Errorf("attention %q, want payment.card_refused", code)
	}
	r.collectRefusesTheCard(inv.ID)
	if len(r.charges.charged) != 1 {
		t.Errorf("Stripe charges %v, want one (the second card, once)", r.charges.charged)
	}
}

// A card saved before the refusal, beside a working default, is attached again
// after the bank refuses the default for good (Stripe redelivers its
// setup_intent.succeeded, or the customer saves it again). The attach takes
// the store's update path, not its insert, and must still make it the default
// and leave the customer exactly one default — never none.
func TestHardDecline_CardAlreadySavedBesideReplacesTheRefusedDefault_RealStore(t *testing.T) {
	r := newHardDeclineRig(t, "Hard Decline Re-attach")
	custID := r.customerWithCard("revoked", "pm_revoked")
	if spare := r.addCard(custID, "pm_spare"); spare.IsDefault {
		t.Fatal("a second card beside a working default became the default")
	}
	inv := r.finalizedInvoice(custID, "INV-HD-4")
	r.charges.answers = []scriptedCharge{
		{err: stripeDeclined("pi_revoked_1", "revocation_of_authorization", "Your card was declined.")},
		{pi: "pi_spare_paid"},
	}
	if _, err := r.chargeAsCycle(inv, "cus_stripe_revoked", "pm_revoked"); err == nil {
		t.Fatal("the revoked-card charge returned no error")
	}
	// The refusal alone does not move the default: the card beside it was
	// saved before, and nothing about it changed.
	r.assertOnlyDefault(custID, "pm_revoked")

	if again := r.addCard(custID, "pm_spare"); !again.IsDefault {
		t.Fatal("re-attaching the spare card did not replace the refused default")
	}
	r.assertOnlyDefault(custID, "pm_spare")
	r.collectPays(inv.ID)
	if len(r.charges.charged) != 2 || r.charges.charged[1] != "pm_spare" {
		t.Errorf("Stripe charges %v, want the spare card charged second", r.charges.charged)
	}
}

// Review of #1360 (round 2): the payment-failed email for a card the bank
// refused for good must not tell the customer the card won't be charged
// again. Collect payment skips it on this invoice (RetryBlockingDecline is
// per invoice), but the charge of the customer's next invoice charges that
// card, and sends the email again. Real Postgres, the production outbox
// sender.
func TestHardDecline_PaymentFailedEmailDoesNotPromiseTheCardIsNotChargedAgain_RealStore(t *testing.T) {
	r := newHardDeclineRig(t, "Hard Decline Email Copy")
	r.charger.SetEmailPaymentFailed(email.NewOutboxSender(email.NewOutboxStore(r.db)), &customerEmailFetcherAdapter{store: r.customers})
	custID := r.customerWithCard("lostx", "pm_lostx")
	lost := func(pi string) scriptedCharge {
		return scriptedCharge{err: stripeDeclined(pi, "lost_card", "Your card was declined.")}
	}
	r.charges.answers = []scriptedCharge{lost("pi_x_1"), lost("pi_x_2")}

	first := r.finalizedInvoice(custID, "INV-X-1")
	if _, err := r.chargeAsCycle(first, "cus_stripe_lostx", "pm_lostx"); err == nil {
		t.Fatal("the lost-card charge returned no error")
	}
	// The customer's next invoice charges the default card, still pm_lostx.
	second := r.finalizedInvoice(custID, "INV-X-2")
	if _, err := r.chargeAsCycle(second, "cus_stripe_lostx", "pm_lostx"); err == nil {
		t.Fatal("the next invoice's charge returned no error")
	}
	if want := []string{"pm_lostx", "pm_lostx"}; strings.Join(r.charges.charged, ",") != strings.Join(want, ",") {
		t.Fatalf("Stripe charges %v, want %v", r.charges.charged, want)
	}

	tx, err := r.db.BeginTx(r.ctx, postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(r.ctx, `SELECT COALESCE(payload->>'reason', '') FROM email_outbox
		WHERE tenant_id = $1 AND email_type = 'payment_failed' ORDER BY created_at, id`, r.tenantID)
	if err != nil {
		t.Fatalf("read email outbox: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var reasons []string
	for rows.Next() {
		var reason string
		if err := rows.Scan(&reason); err != nil {
			t.Fatalf("scan email outbox: %v", err)
		}
		reasons = append(reasons, reason)
	}
	if len(reasons) != 2 {
		t.Fatalf("payment-failed emails %q, want one per charge", reasons)
	}
	for i, reason := range reasons {
		if !strings.Contains(reason, "different card") {
			t.Errorf("email %d reason %q does not ask for a different card", i+1, reason)
		}
		if strings.Contains(strings.ToLower(reason), "again") {
			t.Errorf("email %d reason %q says the card won't be tried again; the next invoice charges it", i+1, reason)
		}
	}
}
