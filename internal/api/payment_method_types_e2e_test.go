package api

import (
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/payment"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenantstripe"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// stripeMethod is a Stripe PaymentMethod of a type other than card, as Stripe
// sends it. Hardcount asks Stripe for cards, but Stripe's Link, and a bank
// account through it, can be saved too; acme_pay stands for a type no code
// knows.
func stripeMethod(id, typ string, created int64) string {
	return fmt.Sprintf(`{"id":%q,"object":"payment_method","type":%q,"created":%d}`, id, typ, created)
}

// TestE2E_NonCardPaymentMethods: a payment method that is not a card,
// saved through setup_intent.succeeded, is stored with its own type, as one
// Hardcount can't charge. It never becomes the default, so the customer is
// not ready to charge, and the API shows its type and chargeable false. A
// card on file stays the default, and removing it promotes no method
// Hardcount can't charge. A finished Checkout session records the newest
// card, whatever else is newer.
func TestE2E_NonCardPaymentMethods(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ts := httptest.NewServer(NewServer(db, clock.Real(), nil))
	defer ts.Close()

	tenantID := testutil.CreateTestTenant(t, db, "Payment Method Types Co")
	key := createAPIKeyWithMode(t, db, tenantID, false)
	call := func(method, path string, req flowReq) flowResp {
		t.Helper()
		req.bearer = key
		return flowDo(t, ts, method, path, req)
	}
	if _, err := tenantstripe.NewStore(db).Upsert(callerCtx(tenantID, false), tenantstripe.UpsertInput{
		TenantID: tenantID, Livemode: false, SecretKey: "sk_test_pm_types", PublishableKey: "pk_test_pm_types",
	}); err != nil {
		t.Fatalf("connect stripe: %v", err)
	}
	const signingSecret = "whsec_pm_types"
	creds := call("PATCH", "/v1/settings/stripe/test/webhook", flowReq{body: map[string]any{"webhook_secret": signingSecret}}).want(t, 200, "set webhook secret").body
	endpoint := "/v1/webhooks/stripe/" + flowStr(creds, "id")

	// Stripe's payment methods by id, and each Stripe customer's saved ones.
	// A list asked for one type gets only that type, as Stripe answers it.
	methods := map[string]string{"pm_flow": stubCard}
	saved := map[string][]string{}
	stub := installStripeStub(t)
	stub.extra = func(call string, form url.Values) (int, string, bool) {
		id := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(call, "GET "), "POST "), "/detach")
		id = strings.TrimPrefix(id, "/v1/payment_methods/")
		switch {
		case call == "GET /v1/payment_methods":
			var data []string
			for _, pm := range saved[form.Get("customer")] {
				if typ := form.Get("type"); typ == "" || strings.Contains(pm, `"type":"`+typ+`"`) {
					data = append(data, pm)
				}
			}
			return 200, `{"object":"list","url":"/v1/payment_methods","has_more":false,"data":[` + strings.Join(data, ",") + `]}`, true
		case strings.HasPrefix(call, "GET /v1/payment_methods/"), strings.HasSuffix(call, "/detach"):
			if pm, ok := methods[id]; ok {
				return 200, pm, true
			}
		}
		return 0, "", false
	}

	newCustomer := func(name string) string {
		t.Helper()
		body := map[string]any{"external_id": "pmt-" + name, "display_name": "PMT " + name, "email": name + "@pm-types.test"}
		return flowStr(call("POST", "/v1/customers", flowReq{body: body}).want(t, 201, name+": create customer").body, "id")
	}
	post := func(what string, event map[string]any) {
		t.Helper()
		payload, sig := signedStripeEvent(t, signingSecret, event)
		flowDo(t, ts, "POST", endpoint, flowReq{header: map[string]string{"Stripe-Signature": sig}, body: payload}).want(t, 200, what)
	}
	// setupSucceeded is Stripe's setup_intent.succeeded for a Hardcount setup
	// link, whose saved method asks to be the default.
	setupSucceeded := func(customerID, pm string) {
		t.Helper()
		post("setup_intent.succeeded "+pm, map[string]any{
			"id": "evt_seti_" + pm, "object": "event", "type": "setup_intent.succeeded",
			"created": time.Now().Unix(), "livemode": false,
			"data": map[string]any{"object": map[string]any{
				"id": "seti_" + pm, "object": "setup_intent", "status": "succeeded", "payment_method": pm,
				"metadata": map[string]any{"hardcount_customer_id": customerID},
			}},
		})
	}
	// checkoutCompleted is Stripe's checkout.session.completed for a hosted
	// payment by the customer, whose Stripe customer is stripeCustomer.
	checkoutCompleted := func(customerID, stripeCustomer string) {
		t.Helper()
		post("checkout.session.completed "+stripeCustomer, map[string]any{
			"id": "evt_cs_" + stripeCustomer, "object": "event", "type": "checkout.session.completed",
			"created": time.Now().Unix(), "livemode": false,
			"data": map[string]any{"object": map[string]any{
				"id": "cs_" + stripeCustomer, "object": "checkout.session", "customer": stripeCustomer,
				"metadata": map[string]any{"hardcount_customer_id": customerID, "hardcount_tenant_id": tenantID},
			}},
		})
	}
	methodsOf := func(customerID string) []map[string]any {
		t.Helper()
		return flowList(call("GET", "/v1/customers/"+customerID+"/payment-methods", flowReq{}).want(t, 200, "list payment methods").body, "data")
	}
	// isMethod checks one listed method's type, chargeable and default flag.
	isMethod := func(what string, pm map[string]any, typ string, chargeable, isDefault bool) {
		t.Helper()
		if flowStr(pm, "type") != typ || pm["chargeable"] != chargeable || pm["is_default"] != isDefault {
			t.Errorf("%s: type=%v chargeable=%v is_default=%v, want %s, %v, %v",
				what, pm["type"], pm["chargeable"], pm["is_default"], typ, chargeable, isDefault)
		}
	}
	// A Hardcount setup link saves a method of each type that is not a card.
	for _, c := range []struct{ pm, typ string }{
		{"pm_link_setup", "link"}, {"pm_bank_setup", "us_bank_account"}, {"pm_acme_setup", "acme_pay"},
	} {
		methods[c.pm] = stripeMethod(c.pm, c.typ, 1767225700)
		cust := newCustomer(c.pm)
		setupSucceeded(cust, c.pm)
		got := methodsOf(cust)
		if len(got) != 1 {
			t.Fatalf("%s: %d methods listed, want 1", c.typ, len(got))
		}
		isMethod("setup link saved "+c.typ, got[0], c.typ, false, false)
	}

	// A hosted payment whose Stripe customer holds an older card Hardcount
	// never recorded and a newer Link method: the checkout records the card,
	// as the default. It looks for the newest card, so a newer method of
	// another type can't hide it.
	olderCard := newCustomer("older-card-newer-link")
	methods["pm_card_older"] = `{"id":"pm_card_older","object":"payment_method","type":"card","created":1767225600,` +
		`"card":{"brand":"visa","last4":"1881","exp_month":12,"exp_year":2030,"fingerprint":"fp_older"}}`
	methods["pm_link_newer"] = stripeMethod("pm_link_newer", "link", 1767226000)
	saved["cus_older_card"] = []string{methods["pm_card_older"], methods["pm_link_newer"]}
	checkoutCompleted(olderCard, "cus_older_card")
	if got := methodsOf(olderCard); len(got) != 1 {
		t.Errorf("older card, then a newer Link method, at checkout: %d methods listed, want the card", len(got))
	} else {
		isMethod("the older card the checkout recorded", got[0], "card", true, true)
	}

	// A customer with a card on file saves a Link method through a setup
	// link: the card stays the default, and the Link method is listed beside
	// it.
	withCard := newCustomer("card-then-link")
	setupSucceeded(withCard, "pm_flow")
	methods["pm_link_beside"] = stripeMethod("pm_link_beside", "link", 1767225900)
	setupSucceeded(withCard, "pm_link_beside")
	got := methodsOf(withCard)
	if len(got) != 2 {
		t.Fatalf("card, then a Link method through a setup link: %d methods listed, want 2", len(got))
	}
	isMethod("the card on file", got[0], "card", true, true)
	isMethod("the Link method beside it", got[1], "link", false, false)
	cardID, linkID := flowStr(got[0], "id"), flowStr(got[1], "id")

	// The Link method can't be made the default, and removing the card leaves
	// the customer with no default.
	if res := call("POST", "/v1/customers/"+withCard+"/payment-methods/"+linkID+"/default", flowReq{}); res.status != 409 {
		t.Errorf("set the Link method as default: status %d, want 409; body: %s", res.status, res.raw)
	}
	call("DELETE", "/v1/customers/"+withCard+"/payment-methods/"+cardID, flowReq{}).want(t, 200, "remove the card")
	got = methodsOf(withCard)
	if len(got) != 1 {
		t.Fatalf("after removing the card: %d methods listed, want 1", len(got))
	}
	isMethod("the Link method after the card is removed", got[0], "link", false, false)
}

// TestE2E_CheckoutOffersNoLink: every Stripe Checkout page Hardcount opens
// sends wallet_options[link][display]=never beside payment_method_types
// [card], so Checkout offers no Link method, which Hardcount could not
// charge: the operator's setup link, the customer's add-a-card link and the
// hosted invoice's payment page.
func TestE2E_CheckoutOffersNoLink(t *testing.T) {
	db := testutil.SetupTestDB(t)
	t.Setenv("HOSTED_INVOICE_BASE_URL", "https://billing.no-link.test")
	t.Setenv("CUSTOMER_PORTAL_URL", "https://app.no-link.test")
	t.Setenv("PAYMENT_UPDATE_URL", "https://app.no-link.test/update-payment")
	t.Setenv("PAYMENT_UPDATE_RETURN_URL", "https://app.no-link.test/payment-method-added")
	ts := httptest.NewServer(NewServer(db, clock.Real(), nil))
	defer ts.Close()

	tenantID := testutil.CreateTestTenant(t, db, "No Link Co")
	key := createAPIKeyWithMode(t, db, tenantID, false)
	call := func(method, path string, body any) flowResp {
		t.Helper()
		return flowDo(t, ts, method, path, flowReq{bearer: key, body: body})
	}
	if _, err := tenantstripe.NewStore(db).Upsert(callerCtx(tenantID, false), tenantstripe.UpsertInput{
		TenantID: tenantID, Livemode: false, SecretKey: "sk_test_no_link", PublishableKey: "pk_test_no_link",
	}); err != nil {
		t.Fatalf("connect stripe: %v", err)
	}
	stub := installStripeStub(t)
	stub.extra = func(call string, form url.Values) (int, string, bool) {
		if call == "POST /v1/checkout/sessions" && form.Get("mode") == "payment" {
			return 200, fmt.Sprintf(`{"id":"cs_no_link","object":"checkout.session","mode":"payment","status":"open","url":"https://checkout.stripe.test/c/cs_no_link","expires_at":%d}`,
				time.Now().Add(time.Hour).Unix()), true
		}
		return 0, "", false
	}
	// noLink checks the Checkout session the last step opened.
	noLink := func(what, mode string) {
		t.Helper()
		form := stub.form("POST /v1/checkout/sessions")
		if form.Get("mode") != mode {
			t.Fatalf("%s: the last Checkout session has mode %q, want %q", what, form.Get("mode"), mode)
		}
		if got := form.Get("wallet_options[link][display]"); got != "never" {
			t.Errorf("%s: wallet_options[link][display] = %q, want never", what, got)
		}
	}

	cust := flowStr(call("POST", "/v1/customers", map[string]any{
		"external_id": "no-link", "display_name": "No Link", "email": "ap@no-link.test",
	}).want(t, 201, "create customer").body, "id")
	call("POST", "/v1/customers/"+cust+"/payment-methods/setup-session", map[string]any{}).want(t, 201, "operator setup link")
	noLink("the operator's setup link", "setup")

	invoiceID := flowStr(call("POST", "/v1/invoices", map[string]any{
		"customer_id": cust,
		"line_items":  []map[string]any{{"description": "Seats", "quantity": 1, "unit_amount_cents": 5000}},
	}).want(t, 201, "create invoice").body, "id")
	call("POST", "/v1/invoices/"+invoiceID+"/finalize", nil).want(t, 200, "finalize")
	inv := flowObj(call("GET", "/v1/invoices/"+invoiceID, nil).want(t, 200, "get invoice").body, "invoice")
	token, err := payment.NewTokenService(db).Create(postgres.WithLivemode(t.Context(), false), tenantID, cust, invoiceID)
	if err != nil {
		t.Fatalf("mint an add-a-card link: %v", err)
	}
	flowDo(t, ts, "POST", "/v1/public/payment-updates/"+token+"/checkout", flowReq{}).want(t, 201, "add-a-card checkout")
	noLink("the customer's add-a-card link", "setup")

	flowDo(t, ts, "POST", "/v1/public/invoices/"+flowStr(inv, "public_token")+"/checkout", flowReq{}).want(t, 200, "hosted invoice checkout")
	noLink("the hosted invoice's payment page", "payment")
}
