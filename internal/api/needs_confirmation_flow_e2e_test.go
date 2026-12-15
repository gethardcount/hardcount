package api

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/leader"
	"github.com/gethardcount/hardcount/internal/platform/leader/leadertest"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenantstripe"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// Stripe's answer to an off-session charge the customer's bank wants them to
// confirm (3-D Secure, test card 4000 0027 6000 3184): a 402 card_error
// whose code and decline code are both authentication_required, with the
// PaymentIntent left at requires_payment_method. The message is the
// developer text the Stripe sandbox walk of 2026-10-22 saw in Hardcount's
// activity (ux-review-2026-10-22-stripe.md, P4).
const (
	confirmDevText = "This payment requires authentication. If the customer is off session, ask them to return to your application and complete the payment."
	confirmRefusal = `{"error":{"type":"card_error","code":"authentication_required","decline_code":"authentication_required","message":%q,"payment_intent":{"id":"pi_3ds_%d","object":"payment_intent","status":"requires_payment_method"}}}`
	confirmDecline = `{"error":{"type":"card_error","code":"card_declined","decline_code":"generic_decline","message":"Your card was declined.","payment_intent":{"id":"pi_nsf_%d","object":"payment_intent","status":"requires_payment_method"}}}`
	confirmPaid    = `{"id":"pi_ok_%d","object":"payment_intent","status":"succeeded","amount":%d,"currency":"usd"}`
)

// confirmStripe stands in for api.stripe.com. It saves cards and answers each
// off-session charge by the card it is asked to charge: a pm_3ds_ card needs
// the customer to confirm, a pm_nsf_ card is declined, and any other card is
// charged.
type confirmStripe struct {
	mu      sync.Mutex
	calls   []string
	charged []string // payment_method of every charge Stripe received
	seq     int
}

func installConfirmStripe(t *testing.T) *confirmStripe {
	t.Helper()
	s := &confirmStripe{}
	charge := twoStepStripe(s.answer)
	prev := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.stripe.com" {
			return prev.RoundTrip(req)
		}
		return charge(req), nil
	})
	t.Cleanup(func() { http.DefaultTransport = prev })
	return s
}

func (s *confirmStripe) answer(req *http.Request) *http.Response {
	form := url.Values{}
	if req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		form, _ = url.ParseQuery(string(b))
	}
	call := req.Method + " " + req.URL.Path
	s.mu.Lock()
	s.calls = append(s.calls, call)
	s.seq++
	n := s.seq
	if call == "POST /v1/payment_intents" {
		s.charged = append(s.charged, form.Get("payment_method"))
	}
	s.mu.Unlock()

	status, body := 200, ""
	switch {
	case call == "POST /v1/customers":
		body = fmt.Sprintf(`{"id":"cus_3ds_%d","object":"customer"}`, n)
	case req.Method == "POST" && strings.HasPrefix(req.URL.Path, "/v1/customers/"):
		body = fmt.Sprintf(`{"id":%q,"object":"customer"}`, strings.TrimPrefix(req.URL.Path, "/v1/customers/"))
	case req.Method == "GET" && strings.HasPrefix(req.URL.Path, "/v1/payment_methods/"):
		id := strings.TrimPrefix(req.URL.Path, "/v1/payment_methods/")
		body = fmt.Sprintf(`{"id":%q,"object":"payment_method","type":"card","card":{"brand":"visa","display_brand":"visa","last4":"3184","exp_month":12,"exp_year":2034,"fingerprint":"fp_%s"}}`, id, id)
	case call == "POST /v1/checkout/sessions":
		body = fmt.Sprintf(`{"id":"cs_3ds_%d","object":"checkout.session","mode":"setup","url":"https://checkout.stripe.test/c/cs_3ds_%d"}`, n, n)
	case call == "POST /v1/payment_intents":
		pm := form.Get("payment_method")
		amount, _ := strconv.Atoi(form.Get("amount"))
		switch {
		case strings.HasPrefix(pm, "pm_3ds_"):
			status, body = 402, fmt.Sprintf(confirmRefusal, confirmDevText, n)
		case strings.HasPrefix(pm, "pm_nsf_"):
			status, body = 402, fmt.Sprintf(confirmDecline, n)
		default:
			body = fmt.Sprintf(confirmPaid, n, amount)
		}
	default:
		status = 404
		body = fmt.Sprintf(`{"error":{"type":"invalid_request_error","message":"stub has no answer for %s"}}`, call)
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

// chargedCards is every card Stripe was asked to charge, in order.
func (s *confirmStripe) chargedCards() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.charged...)
}

// TestE2E_OffSessionCharge_BankNeedsCustomerToConfirm takes an off-session
// charge that Stripe answers with authentication_required (the customer's
// bank wants them to confirm the payment with 3-D Secure) through the real
// router and database (P4 of the Stripe card-flow review, 2026-10-22):
//
//   - the operator's notice says the bank needs the customer to confirm the
//     payment and offers emailing the payment link, not Retry payment, which
//     charges off-session again;
//   - the activity says it in plain words, never Stripe's developer text, and
//     so does Collect payment's answer;
//   - the customer's email says their bank asked them to confirm the payment,
//     with the pay link, and says nothing about a decline;
//   - the automatic charge does not charge the card again;
//   - a different card the customer saves becomes the default, and Collect
//     payment charges it;
//   - control: an ordinary decline is still a decline, offers Retry payment,
//     and its email gives Stripe's message;
//   - Collect payment answers either refusal with a 402 card_error, stored
//     under its Idempotency-Key.
func TestE2E_OffSessionCharge_BankNeedsCustomerToConfirm(t *testing.T) {
	db := testutil.SetupTestDB(t)
	// A configured server queues customer emails, so each one shows up in the
	// outbox.
	t.Setenv("SMTP_HOST", "smtp.needs-confirm.invalid")
	// A setup session with no return_url needs the dashboard address; it has
	// no default.
	t.Setenv("CUSTOMER_PORTAL_URL", "https://app.needs-confirm.test")
	// The customer confirms on the hosted invoice page, which takes payment,
	// and the notice offers to email its link, only with this address set.
	t.Setenv("HOSTED_INVOICE_BASE_URL", "https://billing.needs-confirm.test")
	frozen := time.Date(2027, 5, 3, 9, 0, 0, 0, time.UTC)
	wall := clock.NewFake(frozen)
	srv := NewServer(db, wall, nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	tenantID := testutil.CreateTestTenant(t, db, "Needs Confirm Co")
	key := createAPIKeyWithMode(t, db, tenantID, false)
	call := func(method, path string, req flowReq) flowResp {
		t.Helper()
		req.bearer = key
		return flowDo(t, ts, method, path, req)
	}
	if _, err := tenantstripe.NewStore(db).Upsert(callerCtx(tenantID, false), tenantstripe.UpsertInput{
		TenantID: tenantID, Livemode: false, SecretKey: "sk_test_needs_confirm", PublishableKey: "pk_test_needs_confirm",
	}); err != nil {
		t.Fatalf("connect stripe: %v", err)
	}
	const signingSecret = "whsec_needs_confirm"
	creds := call("PATCH", "/v1/settings/stripe/test/webhook", flowReq{body: map[string]any{"webhook_secret": signingSecret}}).want(t, 200, "set webhook secret").body
	endpoint := "/v1/webhooks/stripe/" + flowStr(creds, "id")
	stripe := installConfirmStripe(t)

	newCustomer := func(name string) string {
		t.Helper()
		return flowStr(call("POST", "/v1/customers", flowReq{body: map[string]any{
			"external_id": "confirm-" + name, "display_name": "Confirm " + name, "email": name + "@needs-confirm.test",
		}}).want(t, 201, name+": create customer").body, "id")
	}
	// saveCard runs the operator's Add payment method link and Stripe's
	// setup_intent.succeeded for the card the customer saved on it.
	saveCard := func(customerID, pm string) {
		t.Helper()
		call("POST", "/v1/customers/"+customerID+"/payment-methods/setup-session", flowReq{body: map[string]any{}}).want(t, 201, "setup session")
		payload, sig := signedStripeEvent(t, signingSecret, map[string]any{
			"id": "evt_setup_" + pm, "object": "event", "type": "setup_intent.succeeded",
			"created": time.Now().Unix(), "livemode": false,
			"data": map[string]any{"object": map[string]any{
				"id": "seti_" + pm, "object": "setup_intent", "status": "succeeded", "payment_method": pm,
				"metadata": map[string]any{"hardcount_customer_id": customerID},
			}},
		})
		flowDo(t, ts, "POST", endpoint, flowReq{header: map[string]string{"Stripe-Signature": sig}, body: payload}).want(t, 200, "setup_intent.succeeded")
	}
	newInvoice := func(customerID, desc string) string {
		t.Helper()
		id := flowStr(call("POST", "/v1/invoices", flowReq{body: map[string]any{
			"customer_id": customerID,
			"line_items":  []map[string]any{{"description": desc, "quantity": 1, "unit_amount_cents": 5000}},
		}}).want(t, 201, "create invoice: "+desc).body, "id")
		call("POST", "/v1/invoices/"+id+"/finalize", flowReq{}).want(t, 200, "finalize: "+desc)
		return id
	}
	getInvoice := func(id string) map[string]any {
		t.Helper()
		return flowObj(call("GET", "/v1/invoices/"+id, flowReq{}).want(t, 200, "get invoice").body, "invoice")
	}
	actionCodes := func(att map[string]any) []string {
		var out []string
		for _, a := range flowList(att, "actions") {
			out = append(out, flowStr(a, "code"))
		}
		return out
	}
	// emailsOf is each payment_failed email queued for the invoice, oldest
	// first: its type, the reason it shows, and which copy it uses.
	type queued struct{ kind, reason, ask string }
	emailsOf := func(invoiceID string) []queued {
		t.Helper()
		tx, err := db.BeginTx(t.Context(), postgres.TxBypass, "")
		if err != nil {
			t.Fatalf("begin tx: %v", err)
		}
		defer postgres.Rollback(tx)
		rows, err := tx.QueryContext(t.Context(), `SELECT email_type, COALESCE(payload->>'reason', ''), COALESCE(payload->>'decline_ask', '')
			FROM email_outbox
			WHERE tenant_id = $1 AND email_type = 'payment_failed'
			  AND payload->>'invoice_number' = (SELECT invoice_number FROM invoices WHERE id = $2)
			ORDER BY created_at, id`, tenantID, invoiceID)
		if err != nil {
			t.Fatalf("read email outbox: %v", err)
		}
		defer func() { _ = rows.Close() }()
		var out []queued
		for rows.Next() {
			var q queued
			if err := rows.Scan(&q.kind, &q.reason, &q.ask); err != nil {
				t.Fatalf("scan email outbox: %v", err)
			}
			out = append(out, q)
		}
		return out
	}
	timeline := func(id string) []map[string]any {
		t.Helper()
		var out []map[string]any
		for _, e := range flowList(call("GET", "/v1/invoices/"+id+"/payment-timeline", flowReq{}).want(t, 200, "payment timeline").body, "events") {
			out = append(out, flowObj(e, "line"))
		}
		return out
	}
	linesOfKind := func(lines []map[string]any, kind string) []map[string]any {
		var out []map[string]any
		for _, l := range lines {
			if flowStr(l, "kind") == kind {
				out = append(out, l)
			}
		}
		return out
	}
	noDevText := func(what, s string) {
		t.Helper()
		if lower := strings.ToLower(s); strings.Contains(lower, "off session") || strings.Contains(lower, "requires authentication") ||
			strings.Contains(lower, "return to your application") {
			t.Errorf("%s shows Stripe's developer text: %q", what, s)
		}
	}

	// A: the customer's only card needs them to confirm off-session charges.
	custA := newCustomer("a")
	saveCard(custA, "pm_3ds_a")
	invA := newInvoice(custA, "May usage")
	if got := stripe.chargedCards(); len(got) != 1 || got[0] != "pm_3ds_a" {
		t.Fatalf("charges at finalize: %v, want one on pm_3ds_a", got)
	}
	inv := getInvoice(invA)
	if flowStr(inv, "status") != "finalized" || flowStr(inv, "payment_status") != "failed" {
		t.Fatalf("invoice A after finalize: status %v payment_status %v, want finalized/failed", inv["status"], inv["payment_status"])
	}

	// The operator's notice.
	att := flowObj(inv, "attention")
	if flowStr(att, "reason") != "payment_failed" || flowStr(att, "code") != "payment.authentication_required" {
		t.Errorf("attention reason %q code %q, want payment_failed / payment.authentication_required", flowStr(att, "reason"), flowStr(att, "code"))
	}
	msg := flowStr(att, "message")
	if !strings.Contains(msg, "bank needs them to confirm") || strings.Contains(strings.ToLower(msg), "declined") {
		t.Errorf("attention message %q, want it to say the bank needs the customer to confirm, and not call it a decline", msg)
	}
	if codes := actionCodes(att); len(codes) != 1 || codes[0] != "send_reminder" {
		t.Errorf("attention actions %v, want only send_reminder (email the payment link); Retry would charge off-session again", codes)
	}
	noDevText("attention detail", flowStr(att, "detail"))

	// The activity, in plain words.
	failed := linesOfKind(timeline(invA), "payment.failed")
	if len(failed) != 1 {
		t.Fatalf("invoice A timeline 'Payment failed' rows: %v, want one", failed)
	}
	problem := flowStr(failed[0], "problem")
	noDevText("the Payment failed row", problem)
	if !strings.Contains(problem, "confirm") {
		t.Errorf("the Payment failed row says %q, want it to say the bank asked the customer to confirm", problem)
	}

	// The customer's email: confirm the payment, with the pay link.
	emails := emailsOf(invA)
	if len(emails) != 1 || emails[0].kind != "payment_failed" {
		t.Fatalf("emails for invoice A after finalize: %+v, want one payment_failed", emails)
	}
	if emails[0].ask != "confirm" {
		t.Errorf("payment_failed email copy %q, want confirm (the bank asked the customer to confirm the payment)", emails[0].ask)
	}
	noDevText("the payment_failed email", emails[0].reason)

	// Collect payment still asks Stripe (an operator's charge is not blocked),
	// and its answer says what happened in plain words.
	collect := call("POST", "/v1/invoices/"+invA+"/collect", flowReq{})
	if collect.status != 402 || flowStr(collect.body, "error", "type") != "card_error" || flowStr(collect.body, "error", "code") != "authentication_required" {
		t.Fatalf("collect on invoice A: %d %s, want 402 card_error authentication_required", collect.status, collect.raw)
	}
	if m := collect.errMessage(); strings.Contains(strings.ToLower(m), "declined") || !strings.Contains(m, "confirm") {
		t.Errorf("collect answered %q, want it to say the customer must confirm the payment, not that the card was declined", m)
	}
	// That charge emails the customer again (one email per failed charge,
	// P3 of the same review), with the same copy.
	emails = emailsOf(invA)
	if last := emails[len(emails)-1]; last.kind != "payment_failed" || last.ask != "confirm" {
		t.Errorf("email after Collect payment: %+v, want a payment_failed asking the customer to confirm", last)
	}

	// B: an ordinary decline, for the control.
	custB := newCustomer("b")
	saveCard(custB, "pm_nsf_b")
	invB := newInvoice(custB, "May usage B")
	attB := flowObj(getInvoice(invB), "attention")
	if flowStr(attB, "code") != "payment.declined" {
		t.Errorf("invoice B attention code %q, want payment.declined", flowStr(attB, "code"))
	}
	if codes := actionCodes(attB); len(codes) != 2 || codes[1] != "retry_payment" {
		t.Errorf("invoice B attention actions %v, want update_payment_method then retry_payment", codes)
	}
	chargesBefore := len(stripe.chargedCards())

	// The automatic charge leaves both declined invoices alone: each waits
	// for the operator or the customer.
	sweep := leadertest.Token(t, testutil.AdminPool(t), clock.WithoutInstant(postgres.WithLivemode(t.Context(), false)), leader.RoleBilling)
	if _, errs := srv.BillingEngine.CollectQueuedInvoices(sweep, 50, nil); len(errs) != 0 {
		t.Fatalf("auto-charge sweep: %v", errs)
	}
	if charged := stripe.chargedCards()[chargesBefore:]; len(charged) != 0 {
		t.Errorf("charges by the automatic charge after the declines: %v, want none", charged)
	}
	// The ordinary decline's email gives Stripe's message for the card error
	// as the reason.
	if emailsB := emailsOf(invB); len(emailsB) != 1 || emailsB[0].reason != "Your card was declined." || emailsB[0].ask != "" {
		t.Errorf("emails for invoice B: %+v, want one payment_failed with Stripe's reason and the ordinary copy", emailsB)
	}

	// Collect payment on B is declined again and answers 402 card_declined.
	// The answer is stored under its Idempotency-Key: the same key gets it
	// back and charges nothing; a new key charges the card again.
	collectB := func(idemKey string) flowResp {
		t.Helper()
		return call("POST", "/v1/invoices/"+invB+"/collect", flowReq{header: map[string]string{"Idempotency-Key": idemKey}})
	}
	chargesBefore = len(stripe.chargedCards())
	declined := collectB("collect-b-1")
	if declined.status != 402 || flowStr(declined.body, "error", "type") != "card_error" ||
		flowStr(declined.body, "error", "code") != "card_declined" || declined.errMessage() != "Card was declined: The card was declined." {
		t.Fatalf("collect on invoice B: %d %s, want 402 card_error card_declined with the reason", declined.status, declined.raw)
	}
	if again := collectB("collect-b-1"); again.status != 402 || string(again.raw) != string(declined.raw) || len(stripe.chargedCards()) != chargesBefore+1 {
		t.Errorf("collect on B again with the same key: %d %s after %d charges, want the stored 402 and no second charge",
			again.status, again.raw, len(stripe.chargedCards())-chargesBefore)
	}
	if fresh := collectB("collect-b-2"); fresh.status != 402 || len(stripe.chargedCards()) != chargesBefore+2 {
		t.Errorf("collect on B with a new key: %d after %d charges, want a second charge and its 402", fresh.status, len(stripe.chargedCards())-chargesBefore)
	}

	// The customer saves a different card through the setup link. It becomes
	// the default, and Collect payment charges it.
	saveCard(custA, "pm_ok_a")
	if code := flowStr(flowObj(getInvoice(invA), "attention"), "code"); code != "payment.declined" {
		t.Errorf("invoice A attention once a different card is the default: %q, want the ordinary payment.declined", code)
	}
	call("POST", "/v1/invoices/"+invA+"/collect", flowReq{}).want(t, 200, "collect on the new card")
	if charged := stripe.chargedCards(); charged[len(charged)-1] != "pm_ok_a" {
		t.Errorf("charges: %v, want the last on pm_ok_a", charged)
	}
	if inv := getInvoice(invA); flowStr(inv, "status") != "paid" {
		t.Errorf("invoice A after Collect payment on the new card: status %v, want paid", inv["status"])
	}
}
