package api

import (
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestE2E_Gate asks the gate with a usage-only key, through the real router and
// database. Each change the operator makes on this server shows on the next
// ask, though the answer before it is held for 5 s.
func TestE2E_Gate(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ts := httptest.NewServer(NewServer(db, clock.Real(), nil))
	t.Cleanup(ts.Close)
	tenantID := testutil.CreateTestTenant(t, db, "Gate Co")
	secret := createAPIKeyWithMode(t, db, tenantID, false)
	otherMode := createAPIKeyWithMode(t, db, tenantID, true)
	call := func(method, path string, body any) flowResp {
		t.Helper()
		return flowDo(t, ts, method, path, flowReq{bearer: secret, body: body})
	}
	do := func(status int, method, path string, body any) map[string]any {
		t.Helper()
		return call(method, path, body).want(t, status, method+" "+path).body
	}
	ingest := flowStr(do(201, "POST", "/v1/api-keys", map[string]any{"name": "proxy", "key_type": "ingest"}), "raw_key")
	answer := func(key, externalID string) flowResp {
		t.Helper()
		return flowDo(t, ts, "GET", "/v1/gate?external_customer_id="+url.QueryEscape(externalID), flowReq{bearer: key}).want(t, 200, "gate")
	}
	expect := func(when, externalID string, serve bool, reason string) flowResp {
		t.Helper()
		r := answer(ingest, externalID)
		if r.body["serve"] != serve || flowStr(r.body, "reason") != reason {
			t.Errorf("%s: %s, want serve=%v %s", when, r.raw, serve, reason)
		}
		return r
	}

	meter := flowStr(do(201, "POST", "/v1/meters", map[string]any{"event_name": "calls", "name": "Calls", "unit": "calls", "aggregation": "sum"}), "id")
	plan := flowStr(do(201, "POST", "/v1/plans", map[string]any{
		"code": "gate", "name": "Gate", "currency": "USD", "billing_interval": "monthly", "base_amount_cents": 0, "base_bill_timing": "in_arrears",
		"prices": []map[string]any{{"meter_id": meter, "mode": "per_unit", "unit_amount_cents": "1"}},
	}), "id")

	const ext = "team/acme 1" // a path could not hold it
	expect("before the customer exists", ext, false, "unknown_customer")
	cust := flowStr(do(201, "POST", "/v1/customers", map[string]any{"external_id": ext, "display_name": "Acme"}), "id")
	expect("a new customer is gated", ext, false, "no_subscription")
	sub := flowStr(do(201, "POST", "/v1/subscriptions", map[string]any{"code": "acme", "display_name": "Acme", "customer_id": cust, "plan_id": plan}), "id")
	// A subscription drops no answer, so this goes through the switch.
	do(200, "PATCH", "/v1/customers/"+cust, map[string]any{"stop_when_credit_runs_out": false})
	expect("the switch is off", ext, true, "not_gated")
	do(200, "PATCH", "/v1/customers/"+cust, map[string]any{"stop_when_credit_runs_out": true})
	expect("no credit", ext, false, "credit_used_up")

	do(201, "POST", "/v1/credits/grant", map[string]any{"customer_id": cust, "currency": "USD", "amount_cents": 500, "description": "prepaid"})
	r := expect("a grant", ext, true, "credit_left")
	if flowStr(r.body, "currency") != "USD" || flowInt(r.body, "estimated_remaining_cents") != 500 || flowStr(r.body, "external_customer_id") != ext || flowInt(r.body, "ask_again_seconds") < 5 {
		t.Errorf("a grant: %s", r.raw)
	}
	// Credit in a currency the customer is not invoiced in counts for nothing.
	do(201, "POST", "/v1/credits/grant", map[string]any{"customer_id": cust, "currency": "EUR", "amount_cents": 9000, "description": "euros"})
	expect("euros as well", ext, true, "credit_left")
	do(201, "POST", "/v1/credits/adjust", map[string]any{"customer_id": cust, "currency": "USD", "amount_cents": -500, "description": "taken back"})
	expect("an adjustment to zero, with euros left", ext, false, "credit_used_up")

	topup := flowStr(do(201, "POST", "/v1/invoices", map[string]any{
		"customer_id": cust,
		"line_items":  []map[string]any{{"description": "Prepaid credit", "quantity": 1, "unit_amount_cents": 900, "commit_granted_cents": 1000}},
	}), "id")
	expect("an unpaid top-up", ext, false, "credit_used_up")
	do(200, "POST", "/v1/invoices/"+topup+"/record-payment", map[string]any{"note": "Wire"})
	expect("the top-up is paid", ext, true, "credit_left")

	// Usage drops no answer. It shows once the answer is due.
	do(201, "POST", "/v1/usage-events", map[string]any{"external_customer_id": ext, "event_name": "calls", "quantity": 1000, "idempotency_key": "gate-1"})
	expect("usage past the credit, at once", ext, true, "credit_left")
	waitUntil := time.Now().Add(20 * time.Second)
	for flowStr(answer(ingest, ext).body, "reason") != "credit_used_up" {
		if time.Now().After(waitUntil) {
			t.Fatal("usage past the credit: still served after 20 s")
		}
		time.Sleep(200 * time.Millisecond)
	}

	if got := flowStr(answer(otherMode, ext).body, "reason"); got != "unknown_customer" {
		t.Errorf("asked in the other mode: %s", got)
	}
	expect("an empty ID", " ", false, "no_customer")
	if r := flowDo(t, ts, "GET", "/v1/gate", flowReq{bearer: ingest}); r.status != 200 || flowStr(r.body, "reason") != "no_customer" {
		t.Errorf("no parameter: %d %s", r.status, r.raw)
	}

	do(200, "POST", "/v1/subscriptions/"+sub+"/cancel", map[string]any{})
	do(200, "PATCH", "/v1/customers/"+cust, map[string]any{"status": "archived"})
	expect("archived", ext, false, "archived_customer")
}
