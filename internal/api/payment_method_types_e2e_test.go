package api

import (
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/clock"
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

// TestE2E_NonCardPaymentMethods: a payment method Stripe saves that is not a
// card is stored with its own type, as one Hardcount can't charge, by both
// webhooks that save methods. It never becomes the default, so the customer
// is not ready to charge, and the API shows its type and chargeable false.
// A card on file stays the default, and removing it promotes no method
// Hardcount can't charge.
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
	setupsCompleted := func(customerID string) int {
		t.Helper()
		return flowCount(t, db, `SELECT count(*) FROM audit_log WHERE tenant_id = $1 AND resource_id = $2
			AND metadata->>'action' = 'payment_setup_completed'`, tenantID, customerID)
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

	// A hosted payment whose Stripe customer saved only a Link method.
	linkOnly := newCustomer("checkout-link-only")
	methods["pm_link_checkout"] = stripeMethod("pm_link_checkout", "link", 1767225800)
	saved["cus_link_only"] = []string{methods["pm_link_checkout"]}
	checkoutCompleted(linkOnly, "cus_link_only")
	if got := methodsOf(linkOnly); len(got) != 1 {
		t.Errorf("checkout saved a Link method: %d methods listed, want 1", len(got))
	} else {
		isMethod("checkout saved a Link method", got[0], "link", false, false)
	}
	if n := setupsCompleted(linkOnly); n != 0 {
		t.Errorf("checkout saved a Link method: %d payment_setup_completed audit rows, want 0 (no method to charge)", n)
	}

	// A customer with a card on file saves a newer Link method at checkout:
	// the card stays the default, and the Link method is listed beside it.
	withCard := newCustomer("card-then-link")
	setupSucceeded(withCard, "pm_flow")
	methods["pm_link_beside"] = stripeMethod("pm_link_beside", "link", 1767225900)
	saved["cus_card_then_link"] = []string{stubCard, methods["pm_link_beside"]}
	checkoutCompleted(withCard, "cus_card_then_link")
	got := methodsOf(withCard)
	if len(got) != 2 {
		t.Fatalf("card, then a Link method at checkout: %d methods listed, want 2", len(got))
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
