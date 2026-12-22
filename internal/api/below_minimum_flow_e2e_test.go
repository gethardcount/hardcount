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

// TestE2E_BelowStripeMinimum takes invoices below Stripe's minimum charge
// ($0.30 USD) through the real router, database and billing run, with Stripe
// answering as it does (400 amount_too_small). It is a refused charge:
//
//   - A: the billing run charges the invoice once. It is then failed and out
//     of the queue, so the next run does not ask Stripe again. The customer
//     gets no email, and the notice says Stripe refused the charge, not that a
//     card was declined. Collect payment asks Stripe again and answers 409.
//   - B: Pay on the hosted page answers 409 and leaves the invoice, and the
//     claim on it, as they were.
//   - C: Stripe's answer can change. Collect records the new one.
func TestE2E_BelowStripeMinimum(t *testing.T) {
	db := testutil.SetupTestDB(t)
	// A configured server queues customer emails, so an email Hardcount wrongly
	// sends shows up in the outbox.
	t.Setenv("SMTP_HOST", "smtp.min-charge.invalid")
	// The hosted page takes payment, and setup sessions return the customer,
	// only with these addresses set; they have no default.
	t.Setenv("HOSTED_INVOICE_BASE_URL", "https://billing.min-charge.test")
	t.Setenv("CUSTOMER_PORTAL_URL", "https://app.min-charge.test")
	srv := NewServer(db, clock.Real(), nil)
	ts := httptest.NewServer(srv)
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
	billingRun := func() {
		t.Helper()
		run := leadertest.Token(t, testutil.AdminPool(t), clock.WithoutInstant(postgres.WithLivemode(t.Context(), false)), leader.RoleBilling)
		if _, errs := srv.BillingEngine.CollectQueuedInvoices(run, 50, nil); len(errs) != 0 {
			t.Fatalf("billing run: %v", errs)
		}
	}
	charges := func() int { return stripe.count("POST /v1/payment_intents") }
	// refused checks the invoice reads as a charge Stripe refused.
	refused := func(what string, inv map[string]any) {
		t.Helper()
		if flowStr(inv, "status") != "finalized" || flowStr(inv, "payment_status") != "failed" || inv["auto_charge_pending"] == true {
			t.Errorf("%s: status=%v payment_status=%v queued=%v, want finalized, failed, not queued", what, inv["status"], inv["payment_status"], inv["auto_charge_pending"])
		}
		att := flowObj(inv, "attention")
		if flowStr(att, "code") != "payment.refused" || !strings.Contains(flowStr(att, "provider_response"), "at least $0.50") {
			t.Errorf("%s: attention %v, want code payment.refused with Stripe's sentence", what, att)
		}
	}

	// A: the card is saved after the finalize, so the billing run makes the
	// first charge.
	custA := newCustomer("a")
	invA := newInvoice(custA, "Quiet month")
	saveCard(custA, "pm_min_a")
	if n := charges(); n != 0 {
		t.Fatalf("charges before the billing run: %d, want 0", n)
	}
	billingRun()
	billingRun()
	if n := charges(); n != 1 {
		t.Errorf("charges after two billing runs: %d, want 1", n)
	}
	refused("after two billing runs", getInvoice(invA))
	collect := call("POST", "/v1/invoices/"+invA+"/collect", flowReq{})
	if collect.status != 409 || collect.errCode() != "amount_below_minimum" || charges() != 2 {
		t.Errorf("collect: status %d code %q, %d charges in all; want 409 amount_below_minimum and 2", collect.status, collect.errCode(), charges())
	}
	refused("after collect", getInvoice(invA))
	if n := customerEmails(invA); n != 0 {
		t.Errorf("payment-failure emails for invoice A: %d, want none", n)
	}

	// B: a customer with no card.
	invB := newInvoice(newCustomer("b"), "One-off")
	before := getInvoice(invB)
	tokenB := flowStr(before, "public_token")
	for i := 1; i <= 2; i++ {
		res := flowDo(t, ts, "POST", "/v1/public/invoices/"+tokenB+"/checkout", flowReq{})
		if res.status != 409 || res.errCode() != "amount_below_minimum" {
			t.Errorf("hosted Pay, click %d: status %d code %q, want 409 amount_below_minimum; body %s", i, res.status, res.errCode(), res.raw)
		}
		if n := flowCount(t, db, `SELECT count(*) FROM checkout_sessions WHERE invoice_id = $1 AND status = 'open'`, invB); n != 0 {
			t.Errorf("click %d: %d open payment-page claims, want 0", i, n)
		}
	}
	after := getInvoice(invB)
	if flowStr(after, "payment_status") != "pending" || flowStr(after, "updated_at") != flowStr(before, "updated_at") {
		t.Errorf("invoice B after Pay: %v updated %v, want pending and unchanged since %v", after["payment_status"], after["updated_at"], before["updated_at"])
	}

	// C: the account now settles in another currency, so Stripe's minimum
	// for this charge drops. Stripe's new answer here is a decline.
	stripe.setMinimum(25)
	call("POST", "/v1/invoices/"+invA+"/collect", flowReq{})
	if code := flowStr(flowObj(getInvoice(invA), "attention"), "code"); code != "payment.declined" {
		t.Errorf("attention code after the decline: %q, want payment.declined", code)
	}
}
