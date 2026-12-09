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
	"github.com/gethardcount/hardcount/internal/tenantstripe"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// Stripe's answers to a charge below its minimum, as Stripe sends them
// (seen on a test-mode account, 2026-10-22): a 400 invalid_request_error
// with code amount_too_small. No PaymentIntent or Checkout Session is made.
const (
	minChargePIRefusal       = `{"error":{"type":"invalid_request_error","code":"amount_too_small","param":"amount","message":"Amount must be at least $0.50 usd"}}`
	minChargeCheckoutRefusal = `{"error":{"type":"invalid_request_error","code":"amount_too_small","message":"The Checkout Session's total amount due must add up to at least $0.50 usd"}}`
	// A charge at or above the minimum is declined: an ordinary failed
	// payment.
	minChargeDecline = `{"error":{"type":"card_error","code":"card_declined","decline_code":"generic_decline","message":"Your card was declined.","payment_intent":{"id":"pi_min_declined_%d","object":"payment_intent","status":"requires_payment_method"}}}`
)

// minChargeStripe stands in for api.stripe.com. It saves cards (customer,
// setup session, payment method), refuses every charge under its minimum (50
// cents unless setMinimum changes it) and every payment-mode Checkout
// Session as below the minimum, and declines a charge at or above it.
type minChargeStripe struct {
	mu      sync.Mutex
	calls   []string
	seq     int
	minimum int
}

// setMinimum changes the minimum Stripe applies, as a change to the
// account's settlement currency does for a converted charge.
func (s *minChargeStripe) setMinimum(cents int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.minimum = cents
}

func installMinChargeStripe(t *testing.T) *minChargeStripe {
	t.Helper()
	s := &minChargeStripe{minimum: 50}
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

func (s *minChargeStripe) answer(req *http.Request) *http.Response {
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
	minimum := s.minimum
	s.mu.Unlock()

	status, body := 200, ""
	switch {
	case call == "POST /v1/customers":
		body = fmt.Sprintf(`{"id":"cus_min_%d","object":"customer"}`, n)
	case req.Method == "POST" && strings.HasPrefix(req.URL.Path, "/v1/customers/"):
		body = fmt.Sprintf(`{"id":%q,"object":"customer"}`, strings.TrimPrefix(req.URL.Path, "/v1/customers/"))
	case req.Method == "GET" && strings.HasPrefix(req.URL.Path, "/v1/payment_methods/"):
		id := strings.TrimPrefix(req.URL.Path, "/v1/payment_methods/")
		body = fmt.Sprintf(`{"id":%q,"object":"payment_method","type":"card","card":{"brand":"visa","display_brand":"visa","last4":"4242","exp_month":12,"exp_year":2034,"fingerprint":"fp_%s"}}`, id, id)
	case call == "POST /v1/checkout/sessions" && form.Get("mode") == "payment":
		status, body = 400, minChargeCheckoutRefusal
	case call == "POST /v1/checkout/sessions":
		body = fmt.Sprintf(`{"id":"cs_min_%d","object":"checkout.session","mode":"setup","url":"https://checkout.stripe.test/c/cs_min_%d"}`, n, n)
	case call == "POST /v1/payment_intents":
		if amount, _ := strconv.Atoi(form.Get("amount")); amount >= minimum {
			status, body = 402, fmt.Sprintf(minChargeDecline, n)
		} else {
			status, body = 400, minChargePIRefusal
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

// count is how many calls Stripe received for "METHOD path" (a payment-mode
// and a setup-mode Checkout Session are both POST /v1/checkout/sessions).
func (s *minChargeStripe) count(call string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.calls {
		if c == call {
			n++
		}
	}
	return n
}

// TestE2E_BelowStripeMinimum_NotADecline takes invoices below Stripe's
// minimum charge ($0.30 USD) through the real router and database, with
// Stripe answering as it does (400 amount_too_small):
//
//   - finalizing charges once; the refusal is not a decline: the invoice stays
//     open and unpaid, the auto-charge queue drops it, the customer gets no
//     email, and the notice tells the operator what to do;
//   - Collect payment asks Stripe again (Stripe answers at once, nothing is
//     charged) and answers with the refusal, also when the customer holds
//     credit that would cover it: credit pays only a usage invoice;
//   - the payment timeline shows each refusal as a warning, not as a failed
//     payment;
//   - the hosted page offers no Pay button; for a customer with no card a
//     Pay click is the first charge, and Stripe's refusal of it is recorded
//     like a charge's: the payment page is freed at once instead of holding
//     charges for an hour (B);
//   - the stamp is Stripe's latest answer, not a permanent fact: once Stripe
//     would take the amount, Collect asks it again and records the new
//     answer, and the hosted page offers Pay again (C).
func TestE2E_BelowStripeMinimum_NotADecline(t *testing.T) {
	db := testutil.SetupTestDB(t)
	// A configured server queues customer emails, so an email Hardcount wrongly
	// sends shows up in the outbox.
	t.Setenv("SMTP_HOST", "smtp.min-charge.invalid")
	// The hosted page takes payment, and setup sessions return the customer,
	// only with these addresses set; they have no default.
	t.Setenv("HOSTED_INVOICE_BASE_URL", "https://billing.min-charge.test")
	t.Setenv("CUSTOMER_PORTAL_URL", "https://app.min-charge.test")
	ts := httptest.NewServer(NewServer(db, clock.Real(), nil))
	defer ts.Close()

	tenantID := testutil.CreateTestTenant(t, db, "Min Charge Co")
	key := createAPIKeyWithMode(t, db, tenantID, false)
	call := func(method, path string, req flowReq) flowResp {
		t.Helper()
		req.bearer = key
		return flowDo(t, ts, method, path, req)
	}
	if _, err := tenantstripe.NewStore(db).Upsert(callerCtx(tenantID, false), tenantstripe.UpsertInput{
		TenantID: tenantID, Livemode: false, SecretKey: "sk_test_min_charge", PublishableKey: "pk_test_min_charge",
	}); err != nil {
		t.Fatalf("connect stripe: %v", err)
	}
	const signingSecret = "whsec_min_charge"
	creds := call("PATCH", "/v1/settings/stripe/test/webhook", flowReq{body: map[string]any{"webhook_secret": signingSecret}}).want(t, 200, "set webhook secret").body
	endpoint := "/v1/webhooks/stripe/" + flowStr(creds, "id")
	stripe := installMinChargeStripe(t)

	newCustomer := func(name string) string {
		t.Helper()
		body := map[string]any{"external_id": "min-" + name, "display_name": "Min " + name, "email": name + "@min-charge.test"}
		return flowStr(call("POST", "/v1/customers", flowReq{body: body}).want(t, 201, name+": create customer").body, "id")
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
			"line_items":  []map[string]any{{"description": desc, "quantity": 1, "unit_amount_cents": 30}},
		}}).want(t, 201, "create invoice: "+desc).body, "id")
		call("POST", "/v1/invoices/"+id+"/finalize", flowReq{}).want(t, 200, "finalize: "+desc)
		return id
	}
	getInvoice := func(id string) map[string]any {
		t.Helper()
		return flowObj(call("GET", "/v1/invoices/"+id, flowReq{}).want(t, 200, "get invoice").body, "invoice")
	}
	customerEmails := func(invoiceID string) int {
		t.Helper()
		return flowCount(t, db, `SELECT count(*) FROM email_outbox
			WHERE tenant_id = $1 AND email_type = 'payment_failed'
			  AND payload->>'invoice_number' = (SELECT invoice_number FROM invoices WHERE id = $2)`, tenantID, invoiceID)
	}
	actionCodes := func(att map[string]any) []string {
		var out []string
		for _, a := range flowList(att, "actions") {
			out = append(out, flowStr(a, "code"))
		}
		return out
	}
	// belowMinimum checks the invoice reads as open and unpaid, out of the
	// auto-charge queue, with Stripe's sentence and the operator's notice.
	belowMinimum := func(what string, inv map[string]any) {
		t.Helper()
		if flowStr(inv, "status") != "finalized" || flowStr(inv, "payment_status") != "pending" {
			t.Errorf("%s: status=%v payment_status=%v, want finalized/pending (not a failed payment)", what, inv["status"], inv["payment_status"])
		}
		if inv["auto_charge_pending"] == true {
			t.Errorf("%s: still queued for the auto-charge sweep", what)
		}
		if !strings.Contains(flowStr(inv, "last_payment_error"), "at least $0.50") {
			t.Errorf("%s: last_payment_error %q, want Stripe's sentence", what, flowStr(inv, "last_payment_error"))
		}
		att := flowObj(inv, "attention")
		if flowStr(att, "reason") != "amount_below_minimum" || flowStr(att, "code") != "payment.amount_too_small" {
			t.Errorf("%s: attention %v, want reason amount_below_minimum, code payment.amount_too_small", what, att)
		}
		if codes := actionCodes(att); len(codes) != 1 || codes[0] != "void_invoice" {
			t.Errorf("%s: attention actions %v, want only void_invoice", what, codes)
		}
		if !strings.Contains(flowStr(att, "provider_response"), "at least $0.50") {
			t.Errorf("%s: provider_response %q, want Stripe's sentence", what, flowStr(att, "provider_response"))
		}
	}

	// A: a customer with a card. Finalizing charges once, and Stripe refuses.
	custA := newCustomer("a")
	saveCard(custA, "pm_min_a")
	invA := newInvoice(custA, "Quiet month")
	if n := stripe.count("POST /v1/payment_intents"); n != 1 {
		t.Fatalf("charges sent at finalize: %d, want 1", n)
	}
	belowMinimum("after finalize", getInvoice(invA))
	if n := customerEmails(invA); n != 0 {
		t.Errorf("payment-failure emails for invoice A: %d, want none", n)
	}

	// Collect payment with no credit to apply asks Stripe again (its minimum
	// for a converted charge can change) and answers with the refusal, a 409
	// the dashboard can name.
	collect := call("POST", "/v1/invoices/"+invA+"/collect", flowReq{})
	if collect.status != 409 || collect.errCode() != "amount_below_minimum" {
		t.Errorf("collect: status %d code %q, want 409 amount_below_minimum; body %s", collect.status, collect.errCode(), collect.raw)
	}
	if n := stripe.count("POST /v1/payment_intents"); n != 2 {
		t.Errorf("charges sent after Collect: %d, want 2 (Collect asks Stripe again)", n)
	}
	belowMinimum("after collect", getInvoice(invA))
	// The payment timeline shows each refusal (finalize, Collect) as a
	// warning that nothing was charged, never as a failed payment.
	lineKinds := func(id string) map[string][]map[string]any {
		t.Helper()
		out := map[string][]map[string]any{}
		for _, e := range flowList(call("GET", "/v1/invoices/"+id+"/payment-timeline", flowReq{}).want(t, 200, "payment timeline").body, "events") {
			l := flowObj(e, "line")
			out[flowStr(l, "kind")] = append(out[flowStr(l, "kind")], l)
		}
		return out
	}
	kindsA := lineKinds(invA)
	if rows := kindsA["payment.failed"]; len(rows) != 0 {
		t.Errorf("invoice A timeline shows %d 'Payment failed' rows, want none: %v", len(rows), rows)
	}
	if rows := kindsA["payment.below_minimum"]; len(rows) != 2 || flowStr(rows[0], "tone") != "warning" || flowStr(rows[1], "tone") != "warning" {
		t.Errorf("invoice A timeline below-minimum rows %v, want two warning rows", rows)
	}

	// The hosted page has no Pay button for it, and a direct POST is refused
	// before Stripe is asked.
	tokenA := flowStr(getInvoice(invA), "public_token")
	if tokenA == "" {
		t.Fatal("invoice A has no public token")
	}
	page := flowDo(t, ts, "GET", "/v1/public/invoices/"+tokenA, flowReq{}).want(t, 200, "hosted page A").body
	if page["pay_enabled"] != false || flowStr(page, "pay_unavailable_reason") != "amount_below_minimum" {
		t.Errorf("hosted page A: pay_enabled=%v reason=%q, want false and amount_below_minimum", page["pay_enabled"], flowStr(page, "pay_unavailable_reason"))
	}
	sessionsBefore := stripe.count("POST /v1/checkout/sessions")
	pay := flowDo(t, ts, "POST", "/v1/public/invoices/"+tokenA+"/checkout", flowReq{})
	if pay.status != 409 || pay.errCode() != "amount_below_minimum" {
		t.Errorf("hosted Pay on A: status %d code %q, want 409 amount_below_minimum", pay.status, pay.errCode())
	}
	if n := stripe.count("POST /v1/checkout/sessions"); n != sessionsBefore {
		t.Errorf("hosted Pay on A asked Stripe for a session (%d calls, was %d)", n, sessionsBefore)
	}

	// Credit pays only a usage invoice: with a credit balance that would
	// cover it, Collect payment still asks Stripe, answers with the refusal,
	// and leaves the credit alone.
	call("POST", "/v1/credits/grant", flowReq{body: map[string]any{
		"customer_id": custA, "currency": "USD", "amount_cents": 50, "description": "Goodwill",
	}}).want(t, 201, "grant credit A")
	if res := call("POST", "/v1/invoices/"+invA+"/collect", flowReq{}); res.status != 409 || res.errCode() != "amount_below_minimum" {
		t.Errorf("collect A with credit: status %d code %q, want 409 amount_below_minimum", res.status, res.errCode())
	}
	if inv := getInvoice(invA); flowStr(inv, "status") != "finalized" || flowInt(inv, "amount_due_cents") != 30 || flowInt(inv, "credits_applied_cents") != 0 {
		t.Errorf("invoice A after Collect with credit: status %v amount due %v credits applied %v, want finalized, 30 and 0",
			inv["status"], inv["amount_due_cents"], inv["credits_applied_cents"])
	}
	if n := stripe.count("POST /v1/payment_intents"); n != 3 {
		t.Errorf("charges sent after Collect with credit: %d, want 3 (Stripe asked again)", n)
	}

	// B: a customer with no card. Hardcount has never charged the invoice, so
	// only the hosted Pay click learns the amount is too small. Stripe
	// refuses the session, and Hardcount records the refusal as it does for a
	// charge: the claim is released, the invoice reads as below the minimum,
	// and the page has no Pay button. A second click is refused before
	// Stripe is asked.
	custB := newCustomer("b")
	invB := newInvoice(custB, "One-off")
	tokenB := flowStr(getInvoice(invB), "public_token")
	for i := 1; i <= 2; i++ {
		res := flowDo(t, ts, "POST", "/v1/public/invoices/"+tokenB+"/checkout", flowReq{})
		if res.status != 409 || res.errCode() != "amount_below_minimum" {
			t.Errorf("hosted Pay on B, click %d: status %d code %q, want 409 amount_below_minimum; body %s", i, res.status, res.errCode(), res.raw)
		}
		if n := flowCount(t, db, `SELECT count(*) FROM checkout_sessions WHERE invoice_id = $1 AND status = 'open'`, invB); n != 0 {
			t.Errorf("click %d: %d open payment-page claims on invoice B, want 0", i, n)
		}
		belowMinimum(fmt.Sprintf("invoice B after Pay click %d", i), getInvoice(invB))
	}
	if n := stripe.count("POST /v1/checkout/sessions") - sessionsBefore; n != 1 {
		t.Errorf("payment-mode sessions asked of Stripe for B: %d, want 1 (the second click is refused before Stripe)", n)
	}
	pageB := flowDo(t, ts, "GET", "/v1/public/invoices/"+tokenB, flowReq{}).want(t, 200, "hosted page B").body
	if pageB["pay_enabled"] != false || flowStr(pageB, "pay_unavailable_reason") != "amount_below_minimum" {
		t.Errorf("hosted page B: pay_enabled=%v reason=%q, want false and amount_below_minimum", pageB["pay_enabled"], flowStr(pageB, "pay_unavailable_reason"))
	}
	if n := customerEmails(invB); n != 0 {
		t.Errorf("payment-failure emails for invoice B: %d, want none", n)
	}

	// C: Stripe's answer changes. A $0.30 invoice is refused at finalize;
	// then Stripe's minimum for it drops (the account now settles in the
	// charge's currency, so no conversion). Collect asks Stripe again rather
	// than answering from the stamp, Stripe's new answer (here a decline) is
	// recorded, and the invoice no longer reads as below the minimum: the
	// notice is the decline's and the hosted page offers Pay.
	custC := newCustomer("c")
	saveCard(custC, "pm_min_c")
	idC := newInvoice(custC, "Converted month")
	belowMinimum("invoice C after finalize", getInvoice(idC))
	stripe.setMinimum(25)
	charges := stripe.count("POST /v1/payment_intents")
	collectC := call("POST", "/v1/invoices/"+idC+"/collect", flowReq{})
	if got := stripe.count("POST /v1/payment_intents") - charges; got != 1 {
		t.Errorf("charges sent by Collect on C: %d, want 1 (Collect asks Stripe again)", got)
	}
	if collectC.errCode() == "amount_below_minimum" {
		t.Errorf("Collect on C answered from the stamp: status %d body %s", collectC.status, collectC.raw)
	}
	invC := getInvoice(idC)
	if flowStr(invC, "payment_status") != "failed" || flowStr(flowObj(invC, "attention"), "reason") == "amount_below_minimum" {
		t.Errorf("invoice C after the decline: payment_status %v attention %v, want failed and not below the minimum", invC["payment_status"], invC["attention"])
	}
	pageC := flowDo(t, ts, "GET", "/v1/public/invoices/"+flowStr(invC, "public_token"), flowReq{}).want(t, 200, "hosted page C").body
	if pageC["pay_enabled"] != true {
		t.Errorf("hosted page C: pay_enabled=%v reason=%q, want Pay offered again", pageC["pay_enabled"], flowStr(pageC, "pay_unavailable_reason"))
	}
}
