package api

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenantstripe"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// A customer buys credit from their cost link. The purchase is refused until
// the account sets customer_topup_min_cents and connects Stripe. Then it
// makes a top-up the customer can pay on its page, which shows none of the
// customer's details, as the cost link shows none. The seller sees it as the
// customer's, with no notice, and the audit log names the customer.
func TestE2E_CustomerBuysCreditFromTheCostLink(t *testing.T) {
	db := testutil.SetupTestDB(t)
	const pages = "https://billing.bob-buys.test"
	t.Setenv("HOSTED_INVOICE_BASE_URL", pages)
	ts := httptest.NewServer(NewServer(db, clock.Real(), nil))
	defer ts.Close()

	tenantID := testutil.CreateTestTenant(t, db, "Bob Buys Co")
	key := createAPIKeyWithMode(t, db, tenantID, false)
	call := func(method, path string, body any) flowResp {
		t.Helper()
		return flowDo(t, ts, method, path, flowReq{bearer: key, body: body})
	}
	cust := flowStr(call("POST", "/v1/customers", map[string]any{
		"external_id": "bob", "display_name": "Bob", "email": "bob@bob-buys.test",
	}).want(t, 201, "create customer").body, "id")
	token := flowStr(call("POST", "/v1/customers/"+cust+"/rotate-cost-dashboard-token", nil).want(t, 200, "rotate token").body, "token")
	buy := func(amount int64, status int, what string) flowResp {
		t.Helper()
		return flowDo(t, ts, "POST", "/v1/public/cost-dashboard/"+token+"/topups", flowReq{body: map[string]any{"amount_cents": amount}}).want(t, status, what)
	}

	if code := flowStr(buy(2000, 409, "purchases off").body, "error", "code"); code != "customer_topup_off" {
		t.Errorf("purchases off: code %q, want customer_topup_off", code)
	}
	// The setting is saved by a dashboard session, so the test writes it.
	ccyEnv{db: db}.exec(t, `INSERT INTO tenant_settings (tenant_id, customer_topup_min_cents) VALUES ($1, 500)
		ON CONFLICT (tenant_id) DO UPDATE SET customer_topup_min_cents = 500`, tenantID)
	if code := flowStr(buy(2000, 409, "Stripe not connected").body, "error", "code"); code != "online_payment_unavailable" {
		t.Errorf("Stripe not connected: code %q, want online_payment_unavailable", code)
	}
	if _, err := tenantstripe.NewStore(db).Upsert(callerCtx(tenantID, false), tenantstripe.UpsertInput{
		TenantID: tenantID, Livemode: false, SecretKey: "sk_test_bob_buys", PublishableKey: "pk_test_bob_buys",
	}); err != nil {
		t.Fatalf("connect stripe: %v", err)
	}
	if param := flowStr(buy(499, 422, "under the smallest").body, "error", "param"); param != "amount_cents" {
		t.Errorf("under the smallest: param %q, want amount_cents", param)
	}

	url := flowStr(buy(2000, 201, "buy").body, "url")
	pageToken, ok := strings.CutPrefix(url, pages+"/invoice/")
	if !ok {
		t.Fatalf("url %q is not a page under %s/invoice/", url, pages)
	}
	page := flowDo(t, ts, "GET", "/v1/public/invoices/"+pageToken, flowReq{}).want(t, 200, "open the page").body
	if flowInt(page, "invoice", "amount_due_cents") != 2000 || page["pay_enabled"] != true || flowInt(page, "topup", "credit_cents") != 2000 {
		t.Errorf("page: due %d, pay_enabled %v, credit %d; want 2000, true, 2000",
			flowInt(page, "invoice", "amount_due_cents"), page["pay_enabled"], flowInt(page, "topup", "credit_cents"))
	}
	if billTo, _ := page["bill_to"].(map[string]any); len(billTo) != 0 {
		t.Errorf("page bill_to = %v, want nothing of the customer's", billTo)
	}

	list := flowList(call("GET", "/v1/invoices?customer_id="+cust, nil).want(t, 200, "list invoices").body, "data")
	if len(list) != 1 {
		t.Fatalf("seller sees %d invoices, want the one top-up", len(list))
	}
	inv := list[0]
	if inv["customer_started"] != true || flowStr(inv, "billing_reason") != "topup" || inv["attention"] != nil {
		t.Errorf("seller's view: customer_started %v, billing_reason %q, attention %v; want true, topup, none",
			inv["customer_started"], flowStr(inv, "billing_reason"), inv["attention"])
	}

	var actorType, actorID string
	tx, err := db.BeginTx(context.Background(), postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if err := tx.QueryRow(`SELECT actor_type, actor_id FROM audit_log WHERE resource_id = $1 AND action = 'create'`,
		flowStr(inv, "id")).Scan(&actorType, &actorID); err != nil {
		t.Fatalf("read the audit row: %v", err)
	}
	if actorType != "customer" || actorID != cust {
		t.Errorf("audit actor %s %s, want customer %s", actorType, actorID, cust)
	}
}
