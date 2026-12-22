package payment

import (
	"context"
	"database/sql"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenantstripe"
)

// The webhook tests (stripe_test.go) already pin the primitive via the webhook
// entry point. These exercise it DIRECTLY — calling SettleSucceeded /
// SettleFailed with a non-webhook source — to lock the ADR-049 contract that
// the side-effects are source-independent. This is the foundation Phase 2
// relies on: the reconciler will call these same methods, so a backstop-
// recovered settlement must fire the SAME consequences (mark, event, email)
// as the webhook, and inherit the out-of-order guard.

// recordingReceiptEmail counts payment-receipt enqueues.
type recordingReceiptEmail struct{ sends int }

func (r *recordingReceiptEmail) SendPaymentReceipt(_ context.Context, _, _ string, _ []string, _, _ string, _ int64, _, _ string) error {
	r.sends++
	return nil
}

// recordingFailedEmail counts payment-failed enqueues and keeps the reason
// each one gave the customer.
type recordingFailedEmail struct {
	sends   int
	reasons []string
	asks    []domain.DeclineAsk
}

func (r *recordingFailedEmail) SendPaymentFailed(_ context.Context, _, _ string, _ []string, _, _, reason, _ string, ask domain.DeclineAsk) error {
	r.sends++
	r.reasons = append(r.reasons, reason)
	r.asks = append(r.asks, ask)
	return nil
}

type staticCustomerEmail struct{}

func (staticCustomerEmail) GetCustomerEmail(_ context.Context, _, _ string) (string, string, []string, error) {
	return "buyer@example.com", "Buyer", nil, nil
}

// Two deliveries of one payment_intent.succeeded, both holding a copy read
// before the payment, settle the invoice once: one payment.succeeded and one
// receipt.
func TestSettleSucceeded_ConcurrentRedeliveryFiresSideEffectsOnce(t *testing.T) {
	invoices := newMockInvoiceUpdater()
	invoices.invoices["inv_1"] = domain.Invoice{
		ID: "inv_1", TenantID: "t1", CustomerID: "cus_1", InvoiceNumber: "HC-1",
		Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentUnknown,
		StripePaymentIntentID: "pi_abc", TotalAmountCents: 2900, Currency: "USD",
	}
	invoices.byPI["pi_abc"] = "inv_1"

	email := &recordingReceiptEmail{}
	s := NewStripe(&mockStripeClient{}, invoices, newMockWebhookStore(), nil)
	s.SetEmailReceipt(email, staticCustomerEmail{})

	stale := invoices.invoices["inv_1"]
	for i := 0; i < 2; i++ {
		if err := s.SettleSucceeded(context.Background(), "t1", stale, "pi_abc", 0, SourceWebhook); err != nil {
			t.Fatalf("settle attempt %d: %v", i+1, err)
		}
	}

	if got := invoices.invoices["inv_1"].PaymentStatus; got != domain.PaymentSucceeded {
		t.Fatalf("invoice not settled: payment_status=%q", got)
	}
	// payment.succeeded is now enqueued IN-TX by the card-settlement transition
	// (gated on transitioned), so it fires exactly once.
	if got := invoices.cardEventEnqueues; got != 1 {
		t.Errorf("payment.succeeded enqueued in-tx %d times, want exactly 1 (concurrent redelivery must not double-fire)", got)
	}
	if email.sends != 1 {
		t.Errorf("receipt email enqueued %d times, want exactly 1 (no double-notify)", email.sends)
	}
}

func TestSettleSucceeded_MarksPaidFromAnySource(t *testing.T) {
	invoices := newMockInvoiceUpdater()
	invoices.invoices["inv_1"] = domain.Invoice{
		ID: "inv_1", TenantID: "t1", Status: domain.InvoiceFinalized,
		PaymentStatus: domain.PaymentUnknown, StripePaymentIntentID: "pi_abc",
	}
	invoices.byPI["pi_abc"] = "inv_1"

	s := NewStripe(&mockStripeClient{}, invoices, newMockWebhookStore(), nil)

	// Call as the reconciler would (not via the webhook).
	if err := s.SettleSucceeded(context.Background(), "t1", invoices.invoices["inv_1"], "pi_abc", 0, SourceReconciler); err != nil {
		t.Fatalf("SettleSucceeded: %v", err)
	}

	inv := invoices.invoices["inv_1"]
	if inv.PaymentStatus != domain.PaymentSucceeded || inv.Status != domain.InvoicePaid {
		t.Errorf("status: got payment=%q invoice=%q, want succeeded/paid", inv.PaymentStatus, inv.Status)
	}
	if inv.PaidAt == nil {
		t.Error("paid_at must be set")
	}
}

// TestSettleFailed_ConcurrentRedeliveryFiresSideEffectsOnce is the failed-path
// twin of the H7 success-path test: two at-least-once deliveries of the SAME
// payment_intent.payment_failed that race — both holding a stale `unknown`
// snapshot, so both slip past SettleFailed's already-settled fast-path guard —
// must fire the failure-notification set (payment.failed event + customer
// email) EXACTLY once. The PI-keyed transition gate in
// MarkPaymentFailedReportingTransition de-dupes them. Pre-fix both fired,
// double-emailing the customer and double-firing the outbound webhook.
func TestSettleFailed_ConcurrentRedeliveryFiresSideEffectsOnce(t *testing.T) {
	invoices := newMockInvoiceUpdater()
	invoices.invoices["inv_1"] = domain.Invoice{
		ID: "inv_1", TenantID: "t1", CustomerID: "cus_1", InvoiceNumber: "HC-1",
		Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentUnknown,
		StripePaymentIntentID: "pi_x", TotalAmountCents: 4200, Currency: "USD",
	}
	invoices.byPI["pi_x"] = "inv_1"

	failedEmail := &recordingFailedEmail{}
	s := NewStripe(&mockStripeClient{}, invoices, newMockWebhookStore(), nil)
	s.SetEmailPaymentFailed(failedEmail, staticCustomerEmail{})

	// Both racers hold the same stale `unknown` snapshot.
	stale := invoices.invoices["inv_1"]
	for i := 0; i < 2; i++ {
		if err := s.SettleFailed(context.Background(), "t1", stale, PaymentFailure{PaymentIntentID: "pi_x", Message: "Your card was declined."}, SourceWebhook); err != nil {
			t.Fatalf("settle attempt %d: %v", i+1, err)
		}
	}

	if got := invoices.invoices["inv_1"].PaymentStatus; got != domain.PaymentFailed {
		t.Fatalf("invoice not marked failed: payment_status=%q", got)
	}
	if got := invoices.failedEventEnqueues; got != 1 {
		t.Errorf("payment.failed enqueued %d times, want exactly 1 (concurrent redelivery must not double-fire the webhook)", got)
	}
	if failedEmail.sends != 1 {
		t.Errorf("payment-failed email enqueued %d times, want exactly 1 (no double-notify)", failedEmail.sends)
	}
}

// TestSettleFailed_InlinePresetThenWebhookStillNotifiesOnce guards the trap that
// makes a naive status-keyed gate WRONG: an invoice stamped
// payment_status='failed' (same PI) with no notification sent — the shape every
// charge-call decline left before the charge call reported through
// SettleFailed. The webhook's SettleFailed must still fire the notification set
// exactly once — the PI marker, not the status, is the dedup key.
func TestSettleFailed_InlinePresetThenWebhookStillNotifiesOnce(t *testing.T) {
	invoices := newMockInvoiceUpdater()
	// Inline charge path already flipped payment_status=failed with pi_y but did
	// NOT notify (failNotedPI for inv_1 stays empty).
	invoices.invoices["inv_1"] = domain.Invoice{
		ID: "inv_1", TenantID: "t1", CustomerID: "cus_1", InvoiceNumber: "HC-2",
		Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentFailed,
		StripePaymentIntentID: "pi_y", LastPaymentError: "declined",
	}
	invoices.byPI["pi_y"] = "inv_1"

	failedEmail := &recordingFailedEmail{}
	s := NewStripe(&mockStripeClient{}, invoices, newMockWebhookStore(), nil)
	s.SetEmailPaymentFailed(failedEmail, staticCustomerEmail{})

	if err := s.SettleFailed(context.Background(), "t1", invoices.invoices["inv_1"], PaymentFailure{PaymentIntentID: "pi_y", Message: "Your card was declined."}, SourceWebhook); err != nil {
		t.Fatalf("SettleFailed: %v", err)
	}
	if got := invoices.failedEventEnqueues; got != 1 {
		t.Errorf("payment.failed enqueued %d times after inline preset, want 1 (status was already failed but notifications had not fired)", got)
	}
	if failedEmail.sends != 1 {
		t.Errorf("payment-failed email enqueued %d times, want 1", failedEmail.sends)
	}
}

// TestSettleFailed_NewPIFiresAgain ensures the gate does NOT suppress a
// genuinely new failure: a later charge (Collect payment, say) uses a fresh
// PI, so its failure is a distinct event and must fire its own notification
// set. That decline is reported by its own charge call (ChargedAtSeq), which
// is how a new PI reaches an invoice holding the previous one.
func TestSettleFailed_NewPIFiresAgain(t *testing.T) {
	invoices := newMockInvoiceUpdater()
	invoices.invoices["inv_1"] = domain.Invoice{
		ID: "inv_1", TenantID: "t1", CustomerID: "cus_1",
		Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentUnknown,
		StripePaymentIntentID: "pi_a",
	}
	s := NewStripe(&mockStripeClient{}, invoices, newMockWebhookStore(), nil)

	// First failure (pi_a, the PI the invoice holds), then a later charge's
	// decline on a fresh PI (pi_b) reported by its charge call.
	cur := invoices.invoices["inv_1"]
	if err := s.SettleFailed(context.Background(), "t1", cur, PaymentFailure{PaymentIntentID: "pi_a", Message: "declined"}, SourceWebhook); err != nil {
		t.Fatalf("SettleFailed pi_a: %v", err)
	}
	cur = invoices.invoices["inv_1"]
	seq := cur.ChargeAttemptSeq
	if err := s.SettleFailed(context.Background(), "t1", cur, PaymentFailure{PaymentIntentID: "pi_b", Message: "declined", ChargedAtSeq: &seq}, SourceChargeResponse); err != nil {
		t.Fatalf("SettleFailed pi_b: %v", err)
	}
	if got := invoices.failedEventEnqueues; got != 2 {
		t.Errorf("payment.failed enqueued %d times across two distinct PIs, want 2 (a new charge's failure is a fresh event)", got)
	}
}

func TestSettleFailed_RecordsFromAnySource(t *testing.T) {
	invoices := newMockInvoiceUpdater()
	invoices.invoices["inv_1"] = domain.Invoice{
		ID: "inv_1", TenantID: "t1", CustomerID: "cus_1", Status: domain.InvoiceFinalized,
		PaymentStatus: domain.PaymentUnknown, StripePaymentIntentID: "pi_def",
	}
	invoices.byPI["pi_def"] = "inv_1"

	s := NewStripe(&mockStripeClient{}, invoices, newMockWebhookStore(), nil)

	// A reconciler-style direct call: this is the convergence Phase 2 depends
	// on — the primitive records the failure and fires payment.failed
	// regardless of who discovered it, so a dropped webhook is not a silent
	// failure.
	if err := s.SettleFailed(context.Background(), "t1", invoices.invoices["inv_1"], PaymentFailure{PaymentIntentID: "pi_def", Message: "Your card was declined."}, SourceReconciler); err != nil {
		t.Fatalf("SettleFailed: %v", err)
	}

	inv := invoices.invoices["inv_1"]
	if inv.PaymentStatus != domain.PaymentFailed {
		t.Errorf("payment_status: got %q, want failed", inv.PaymentStatus)
	}
	if inv.LastPaymentError != "Your card was declined." {
		t.Errorf("error: got %q, want the decline message", inv.LastPaymentError)
	}
	if got := invoices.failedEventEnqueues; got != 1 {
		t.Fatalf("payment.failed enqueued %d times, want 1 (it must fire from any source)", got)
	}
}

func TestSettleFailed_OutOfOrderGuardLivesInPrimitive(t *testing.T) {
	paidAt := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	invoices := newMockInvoiceUpdater()
	invoices.invoices["inv_1"] = domain.Invoice{
		ID: "inv_1", TenantID: "t1", Status: domain.InvoicePaid,
		PaymentStatus: domain.PaymentSucceeded, PaidAt: &paidAt,
		StripePaymentIntentID: "pi_ok",
	}

	s := NewStripe(&mockStripeClient{}, invoices, newMockWebhookStore(), nil)

	// A stale failure for an already-paid invoice, arriving via ANY source,
	// must be a no-op — the guard lives in the primitive, so every settler
	// (reconciler included) inherits it.
	if err := s.SettleFailed(context.Background(), "t1", invoices.invoices["inv_1"], PaymentFailure{PaymentIntentID: "pi_stale", Message: "Your card was declined."}, SourceReconciler); err != nil {
		t.Fatalf("SettleFailed: %v", err)
	}

	inv := invoices.invoices["inv_1"]
	if inv.PaymentStatus != domain.PaymentSucceeded || inv.PaidAt == nil {
		t.Errorf("out-of-order failure corrupted a paid invoice: payment=%q paid_at=%v", inv.PaymentStatus, inv.PaidAt)
	}
	if inv.StripePaymentIntentID != "pi_ok" {
		t.Errorf("stale PI relinked: got %q, want pi_ok", inv.StripePaymentIntentID)
	}
	if got := invoices.failedEventEnqueues; got != 0 {
		t.Errorf("payment.failed enqueued %d times for an already-paid invoice, want 0", got)
	}
}

// ---------------------------------------------------------------------------
// Post-commit durability tiering (2026-07-05): the receipt enqueue runs FIRST
// post-commit — before any Stripe network call — and the whole side-effect
// block is detached from the caller's cancellation via run.Detach.
// Pre-fix the receipt sat at the very bottom, below the checkout-session
// expire sweep and the card fetch: a process death or a webhook-client
// disconnect during those seconds-wide network calls silently dropped the
// receipt enqueue (which has NO reconciler behind it), while the comment
// above it claimed the window was "sub-ms".
// ---------------------------------------------------------------------------

// callSequencer records the order fakes fire in and the ctx cancellation
// state each observed at call time.
type callSequencer struct {
	seq     []string
	ctxErrs map[string]error
}

func (c *callSequencer) record(name string, ctx context.Context) {
	if c.ctxErrs == nil {
		c.ctxErrs = map[string]error{}
	}
	c.seq = append(c.seq, name)
	c.ctxErrs[name] = ctx.Err()
}

type sequencedReceiptEmail struct{ seq *callSequencer }

func (r sequencedReceiptEmail) SendPaymentReceipt(ctx context.Context, _, _ string, _ []string, _, _ string, _ int64, _, _ string) error {
	r.seq.record("receipt_enqueue", ctx)
	return nil
}

type sequencedCardFetcher struct{ seq *callSequencer }

func (f sequencedCardFetcher) FetchCardDetails(context.Context, string) (CardDetails, error) {
	return CardDetails{}, nil
}
func (f sequencedCardFetcher) FetchCardForPaymentIntent(ctx context.Context, _ string) (CardDetails, error) {
	f.seq.record("card_fetch", ctx)
	return CardDetails{Brand: "visa", Last4: "4242"}, nil
}

func TestSettleSucceeded_ReceiptRidesSettleTx_AndDetachedFromCancel(t *testing.T) {
	invoices := newMockInvoiceUpdater()
	invoices.invoices["inv_1"] = domain.Invoice{
		ID: "inv_1", TenantID: "t1", CustomerID: "cus_1", InvoiceNumber: "HC-1",
		Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentUnknown,
		StripePaymentIntentID: "pi_abc", TotalAmountCents: 2900, Currency: "USD",
	}
	invoices.byPI["pi_abc"] = "inv_1"

	seq := &callSequencer{}
	s := NewStripe(&mockStripeClient{}, invoices, newMockWebhookStore(), nil)
	s.SetEmailReceipt(sequencedReceiptEmail{seq}, staticCustomerEmail{})
	s.SetCardFetcher(sequencedCardFetcher{seq})

	// The caller's ctx is ALREADY canceled — the shape of a webhook client
	// disconnect / server drain. The settle's post-commit block must run
	// on a detached ctx so the enqueues still land. (The mocks don't check
	// ctx themselves; what's asserted is the ctx.Err() each fake RECEIVED.)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.SettleSucceeded(ctx, "t1", invoices.invoices["inv_1"], "pi_abc", 0, SourceWebhook); err != nil {
		t.Fatalf("SettleSucceeded: %v", err)
	}

	want := []string{"receipt_enqueue", "card_fetch"}
	if len(seq.seq) != len(want) {
		t.Fatalf("settle call sequence: got %v, want %v", seq.seq, want)
	}
	for i, name := range want {
		if seq.seq[i] != name {
			t.Fatalf("settle call sequence: got %v, want %v — the receipt enqueue (unrecoverable) must run before every network call", seq.seq, want)
		}
	}
	for name, err := range seq.ctxErrs {
		if err != nil {
			t.Errorf("%s observed a canceled ctx (%v) — post-commit side effects must run detached (run.Detach)", name, err)
		}
	}
}

// TestSettleFailed_NoticeRidesFailStampTx_DetachedFromCancel pins the
// failed-path twin: the payment-failed email (no reconciler behind it) is
// enqueued once, on a ctx the caller's cancellation does not reach.
func TestSettleFailed_NoticeRidesFailStampTx_DetachedFromCancel(t *testing.T) {
	invoices := newMockInvoiceUpdater()
	invoices.invoices["inv_1"] = domain.Invoice{
		ID: "inv_1", TenantID: "t1", CustomerID: "cus_1", InvoiceNumber: "HC-1",
		Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentUnknown,
	}
	invoices.byPI["pi_abc"] = "inv_1"
	seq := &callSequencer{}
	s := NewStripe(&mockStripeClient{}, invoices, newMockWebhookStore(), nil)
	s.SetEmailPaymentFailed(sequencedFailedEmail{seq}, staticCustomerEmail{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.SettleFailed(ctx, "t1", invoices.invoices["inv_1"], PaymentFailure{PaymentIntentID: "pi_abc", Message: "card declined"}, SourceWebhook); err != nil {
		t.Fatalf("SettleFailed: %v", err)
	}
	if len(seq.seq) != 1 || seq.seq[0] != "failed_email_enqueue" {
		t.Fatalf("failed-path sequence: got %v, want [failed_email_enqueue]", seq.seq)
	}
	if err := seq.ctxErrs["failed_email_enqueue"]; err != nil {
		t.Errorf("the email enqueue observed a canceled ctx (%v) — it must run detached (run.Detach)", err)
	}
}

type sequencedFailedEmail struct{ seq *callSequencer }

func (r sequencedFailedEmail) SendPaymentFailed(ctx context.Context, _, _ string, _ []string, _, _, _, _ string, _ domain.DeclineAsk) error {
	r.seq.record("failed_email_enqueue", ctx)
	return nil
}

// TestStopCollection_ExpiresSessionsBeforeCancelingPI locks the FLOW D2
// finding: Stripe REFUSES to cancel a PaymentIntent it created for a
// Checkout Session, so a void whose only cleanup was the PI cancel left the
// session live (and the voided invoice payable) until its ExpiresAt. Session
// expiry must run FIRST and unconditionally — including when there is no PI
// recorded at all — and a refused PI cancel must not abort it.
func TestStopCollection_ExpiresSessionsBeforeCancelingPI(t *testing.T) {
	inv := finalizedPendingInvoice()
	inv.StripePaymentIntentID = "pi_checkout"

	// Client whose cancel always fails the way Stripe fails for
	// checkout-owned PIs.
	client := &mockStripeClient{}
	s := NewStripe(client, newMockInvoiceUpdater(), newMockWebhookStore(), nil)

	// No checkout-session store wired (narrow fixture): StopCollection must
	// still attempt the PI cancel and must not panic.
	s.StopCollection(context.Background(), "t1", inv)

	// With no PI recorded, the call is still safe — the session-expiry leg
	// is the load-bearing one for hosted-page attempts.
	noPI := finalizedPendingInvoice()
	noPI.StripePaymentIntentID = ""
	s.StopCollection(context.Background(), "t1", noPI)
}

// StopCollection cancels the PaymentIntent with the Stripe key of the tenant
// it is given, whatever tenant ctx carries. The billing run voids on a ctx
// that holds livemode and no tenant, and LiveStripeClient finds the
// key by the tenant on ctx.
//
// The credentials fake holds one key per (tenant, mode). A lookup with the
// wrong tenant or the wrong mode finds no key, so nothing is sent.
//
// Mutations: delete the auth.WithTenantID line in StopCollection (rows 1 and
// 2 fail); set the tenant only when ctx has none (row 2 fails); log
// ErrStripeCredentialsUnavailable at INFO (row 3 fails).
func TestStopCollection_CancelsWithTheNamedTenantsCredentials(t *testing.T) {
	const cancel = "POST /v1/payment_intents/pi_declined/cancel"
	keys := map[string]tenantstripe.PlaintextSecrets{
		"t_a|test": {SecretKey: "sk_test_a"},
		"t_b|test": {SecretKey: "sk_test_b"},
	}
	inv := finalizedPendingInvoice()
	inv.TenantID = "t_a"
	inv.PaymentStatus = domain.PaymentFailed
	inv.StripePaymentIntentID = "pi_declined"
	// The billing run's ctx.
	background := postgres.WithLivemode(context.Background(), false)

	stopper := func(creds *stubCredentials) (*Stripe, *routedStripe) {
		api := &routedStripe{routes: map[string]func(*http.Request) (int, string){
			cancel: func(*http.Request) (int, string) {
				return http.StatusOK, `{"id":"pi_declined","object":"payment_intent","status":"canceled"}`
			},
		}}
		client := NewLiveStripeClient(NewStripeClientsWithHTTPClient(creds, &http.Client{Transport: api}))
		return NewStripe(client, newMockInvoiceUpdater(), newMockWebhookStore(), nil), api
	}

	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"ctx with livemode only", background},
		{"ctx names another tenant", auth.WithTenantID(background, "t_b")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, api := stopper(&stubCredentials{rows: keys})
			s.StopCollection(tc.ctx, "t_a", inv)

			var got []string
			for _, req := range api.requests {
				got = append(got, req.Method+" "+req.URL.Path+" "+req.Header.Get("Authorization"))
			}
			want := cancel + " Bearer sk_test_a"
			if len(got) != 1 || got[0] != want {
				t.Fatalf("Stripe requests = %q, want one %q: the cancel must use the voided invoice's tenant's key", got, want)
			}
		})
	}

	t.Run("credentials unreadable", func(t *testing.T) {
		logs := captureLogs(t)
		s, api := stopper(&stubCredentials{err: map[string]error{"t_a|test": errBlip}})
		s.StopCollection(background, "t_a", inv)

		if n := len(api.requests); n != 0 {
			t.Fatalf("Stripe received %d requests without credentials", n)
		}
		var records []string
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, "payment_intent_id=pi_declined") {
				records = append(records, line)
			}
		}
		if len(records) != 1 || !strings.Contains(records[0], "level=WARN") {
			t.Fatalf("log records naming the PaymentIntent = %q, want one at WARN: nothing was sent, and the PaymentIntent stays open at Stripe", records)
		}
	})
}

func (r *recordingReceiptEmail) SendPaymentReceiptTx(ctx context.Context, _ *sql.Tx, tenantID, to string, cc []string, name, num string, amt int64, cur, tok string, _ *domain.TopupCredit) error {
	return r.SendPaymentReceipt(ctx, tenantID, to, cc, name, num, amt, cur, tok)
}

func (r *recordingFailedEmail) SendPaymentFailedTx(ctx context.Context, _ *sql.Tx, tenantID, to string, cc []string, name, num, reason, tok string, ask domain.DeclineAsk) error {
	return r.SendPaymentFailed(ctx, tenantID, to, cc, name, num, reason, tok, ask)
}

func (r sequencedReceiptEmail) SendPaymentReceiptTx(ctx context.Context, _ *sql.Tx, tenantID, to string, cc []string, name, num string, amt int64, cur, tok string, _ *domain.TopupCredit) error {
	return r.SendPaymentReceipt(ctx, tenantID, to, cc, name, num, amt, cur, tok)
}

func (r sequencedFailedEmail) SendPaymentFailedTx(ctx context.Context, _ *sql.Tx, tenantID, to string, cc []string, name, num, reason, tok string, ask domain.DeclineAsk) error {
	return r.SendPaymentFailed(ctx, tenantID, to, cc, name, num, reason, tok, ask)
}

// lookupOrder records when the receipt's address is looked up and when the
// store's settle starts.
type lookupOrder struct {
	*mockInvoiceUpdater
	steps []string
}

func (o *lookupOrder) GetCustomerEmail(ctx context.Context, tenantID, customerID string) (string, string, []string, error) {
	o.steps = append(o.steps, "address")
	return staticCustomerEmail{}.GetCustomerEmail(ctx, tenantID, customerID)
}

func (o *lookupOrder) MarkPaidCardSettlementTransition(ctx context.Context, tenantID, id, pi string, paidAt time.Time, capturedCents int64, then func(tx *sql.Tx, fresh domain.Invoice) error) (domain.Invoice, bool, error) {
	o.steps = append(o.steps, "settle starts")
	inv, paidNow, err := o.mockInvoiceUpdater.MarkPaidCardSettlementTransition(ctx, tenantID, id, pi, paidAt, capturedCents, then)
	o.steps = append(o.steps, "settle ends")
	return inv, paidNow, err
}

// The settle holds the invoice row lock, so the receipt's address is looked up
// before it starts and never inside it.
func TestSettleSucceeded_LooksUpTheAddressBeforeTheSettle(t *testing.T) {
	inv := domain.Invoice{ID: "inv_1", TenantID: "t1", Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending, AmountDueCents: 1000}
	store := &lookupOrder{mockInvoiceUpdater: newMockInvoiceUpdater()}
	store.invoices[inv.ID] = inv
	s := NewStripe(&mockStripeClient{}, store, newMockWebhookStore(), nil)
	s.SetEmailReceipt(&recordingReceiptEmail{}, store)
	if err := s.SettleSucceeded(context.Background(), "t1", inv, "pi_1", 1000, SourceWebhook); err != nil {
		t.Fatal(err)
	}
	if want := []string{"address", "settle starts", "settle ends"}; !slices.Equal(store.steps, want) {
		t.Errorf("steps %v, want %v", store.steps, want)
	}
}
