package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/gate"
	"github.com/gethardcount/hardcount/internal/integrations/litellm"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenantstripe"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestE2E_Gate asks the gate with a usage-only key, through the real router and
// database, on two servers over one database, as two replicas. Each change made
// on the first shows on the next ask of both, though both hold the answer from
// before it.
func TestE2E_Gate(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ts := httptest.NewServer(NewServer(db, clock.Real(), nil))
	t.Cleanup(ts.Close)
	replica := httptest.NewServer(NewServer(db, clock.Real(), nil))
	t.Cleanup(replica.Close)
	tenantID := testutil.CreateTestTenant(t, db, "Gate Co")
	secret := createAPIKeyWithMode(t, db, tenantID, false)
	otherMode := createAPIKeyWithMode(t, db, tenantID, true)
	do := func(status int, method, path string, body any) map[string]any {
		t.Helper()
		return flowDo(t, ts, method, path, flowReq{bearer: secret, body: body}).want(t, status, method+" "+path).body
	}
	ingest := flowStr(do(201, "POST", "/v1/api-keys", map[string]any{"name": "proxy", "key_type": "ingest"}), "raw_key")
	const ext = "team/acme 1" // a path could not hold it
	gate := func(srv *httptest.Server, key, query string) flowResp {
		t.Helper()
		return flowDo(t, srv, "GET", "/v1/gate"+query, flowReq{bearer: key})
	}
	// expect asks both servers. cents below 0: no figure is read.
	expect := func(when, reason string, cents int64) {
		t.Helper()
		for i, srv := range []*httptest.Server{ts, replica} {
			r := gate(srv, ingest, "?external_customer_id="+url.QueryEscape(ext)).want(t, 200, when)
			serve := reason == "credit_left" || reason == "not_gated"
			if r.body["serve"] != serve || flowStr(r.body, "reason") != reason || (r.body["estimated_remaining_cents"] == nil) != (cents < 0) ||
				cents >= 0 && (flowInt(r.body, "estimated_remaining_cents") != cents || flowStr(r.body, "currency") != "USD") || flowStr(r.body, "external_customer_id") != ext {
				t.Errorf("%s, server %d: %s, want serve=%v %s %d", when, i+1, r.raw, serve, reason, cents)
			}
		}
	}

	meter := flowStr(do(201, "POST", "/v1/meters", map[string]any{"event_name": "calls", "name": "Calls", "unit": "calls"}), "id")
	plan := flowStr(do(201, "POST", "/v1/plans", map[string]any{
		"code": "gate", "name": "Gate", "currency": "USD",
		"prices": []map[string]any{{"meter_id": meter, "unit_amount_cents": "1"}},
	}), "id")

	expect("before the customer exists", "unknown_customer", -1)
	cust := flowStr(do(201, "POST", "/v1/customers", map[string]any{"external_id": ext, "display_name": "Acme"}), "id")
	expect("a new customer", "no_plan", -1)
	setPlan := func() { t.Helper(); do(200, "POST", "/v1/customers/"+cust+"/plan", map[string]any{"plan_id": plan}) }
	endPlan := func() { t.Helper(); do(200, "DELETE", "/v1/customers/"+cust+"/plan", nil) }
	setPlan()
	expect("a subscription's start", "credit_used_up", 0)
	patch := func(body map[string]any) { t.Helper(); do(200, "PATCH", "/v1/customers/"+cust, body) }
	patch(map[string]any{"stop_when_credit_runs_out": false})
	expect("the switch, off", "not_gated", -1)
	patch(map[string]any{"stop_when_credit_runs_out": true})
	expect("the switch, on", "credit_used_up", 0)

	credit := func(route, currency string, cents int) {
		t.Helper()
		do(201, "POST", "/v1/credits/"+route, map[string]any{"customer_id": cust, "currency": currency, "amount_cents": cents, "description": "test"})
	}
	credit("grant", "USD", 10000)
	expect("a grant", "credit_left", 10000)
	credit("grant", "EUR", 9000)
	expect("a grant in a currency the customer is not invoiced in", "credit_left", 10000)
	credit("adjust", "USD", -4000)
	expect("an adjustment", "credit_left", 6000)

	topup := func(cents int) string {
		t.Helper()
		return flowStr(do(201, "POST", "/v1/invoices", map[string]any{
			"customer_id": cust,
			"line_items":  []map[string]any{{"description": "Prepaid credit", "quantity": 1, "unit_amount_cents": cents, "commit_granted_cents": cents}},
		}), "id")
	}
	bank := topup(1000)
	expect("an unpaid top-up", "credit_left", 6000)
	do(200, "POST", "/v1/invoices/"+bank+"/record-payment", map[string]any{"note": "Wire"})
	expect("a top-up's payment", "credit_left", 7000)
	relief := do(201, "POST", "/v1/credit-notes", map[string]any{"invoice_id": bank, "commit_relief": map[string]any{"retire_all": true}})
	expect("a top-up's refund", "credit_left", 7000-flowInt(relief, "commit_retired_cents"))
	if flowInt(relief, "commit_retired_cents") != 1000 {
		t.Fatalf("the refund took %d back, want 1000", flowInt(relief, "commit_retired_cents"))
	}

	invoice := func(cents int) string {
		t.Helper()
		id := flowStr(do(201, "POST", "/v1/invoices", map[string]any{
			"customer_id": cust,
			"line_items":  []map[string]any{{"description": "Seats", "quantity": 1, "unit_amount_cents": cents}},
		}), "id")
		do(200, "POST", "/v1/invoices/"+id+"/finalize", nil)
		// Credit pays only a usage invoice, so the invoice is made one. Collect
		// draws the credit, and answers 409 paid_from_credit when some is left due.
		markUsageInvoice(t, db, id)
		flowDo(t, ts, "POST", "/v1/invoices/"+id+"/collect", flowReq{bearer: secret})
		return id
	}
	big := invoice(20000)
	expect("an invoice draws the balance", "credit_used_up", 0)
	do(200, "POST", "/v1/invoices/"+big+"/void", nil)
	expect("a void's returned credit", "credit_left", 6000)
	invoice(1000)
	expect("an invoice paid by credit", "credit_left", 5000)

	// A card pays a top-up, and the bank takes the money back.
	if _, err := tenantstripe.NewStore(db).Upsert(callerCtx(tenantID, false), tenantstripe.UpsertInput{
		TenantID: tenantID, Livemode: false, SecretKey: "sk_test_gate", PublishableKey: "pk_test_gate",
	}); err != nil {
		t.Fatal(err)
	}
	const signingSecret = "whsec_gate"
	endpoint := "/v1/webhooks/stripe/" + flowStr(do(200, "PATCH", "/v1/settings/stripe/test/webhook", map[string]any{"webhook_secret": signingSecret}), "id")
	installStripeStub(t)
	deliver := func(eventType string, object map[string]any) {
		t.Helper()
		payload, sig := signedStripeEvent(t, signingSecret, map[string]any{
			"id": "evt_gate_" + eventType, "object": "event", "type": eventType, "created": time.Now().Unix(), "livemode": false,
			"data": map[string]any{"object": object},
		})
		flowDo(t, ts, "POST", endpoint, flowReq{header: map[string]string{"Stripe-Signature": sig}, body: payload}).want(t, 200, eventType)
	}
	card := topup(3000)
	deliver("payment_intent.succeeded", map[string]any{
		"id": "pi_gate", "object": "payment_intent", "status": "succeeded", "amount": 3000, "currency": "usd",
		"metadata": map[string]any{"hardcount_tenant_id": tenantID, "hardcount_invoice_id": card, "hardcount_customer_id": cust},
	})
	expect("a top-up paid by card", "credit_left", 8000)
	deliver("charge.dispute.closed", map[string]any{
		"id": "du_gate", "object": "dispute", "amount": 3000, "currency": "usd", "charge": "ch_gate", "payment_intent": "pi_gate",
		"reason": "fraudulent", "status": "lost", "created": time.Now().Add(-time.Hour).Unix(), "livemode": false, "metadata": map[string]any{},
		"is_charge_refundable": false, "balance_transactions": []any{},
		"evidence_details": map[string]any{"due_by": time.Now().Unix(), "has_evidence": false, "past_due": false, "submission_count": 0},
	})
	expect("a lost dispute", "credit_left", 5000)

	// Usage changes no mark. It shows once the figure's read is due.
	do(201, "POST", "/v1/usage-events", map[string]any{"external_customer_id": ext, "event_name": "calls", "quantity": 7000, "idempotency_key": "gate-1"})
	expect("usage past the credit, at once", "credit_left", 5000)
	until := time.Now().Add(20 * time.Second)
	for flowStr(gate(ts, ingest, "?external_customer_id="+url.QueryEscape(ext)).body, "reason") != "credit_used_up" {
		if time.Now().After(until) {
			t.Fatal("usage past the credit: still served after 20 s")
		}
		time.Sleep(200 * time.Millisecond)
	}

	endPlan()
	expect("a subscription's cancel", "no_plan", -1)
	setPlan()
	expect("another subscription", "credit_used_up", 0)
	endPlan()
	patch(map[string]any{"status": "archived"})
	expect("an archive", "archived_customer", -1)

	for query, want := range map[string]string{"": "no_customer", "?external_customer_id=%20": "no_customer", "?external_customer_id=a%00b": "unknown_customer", "?external_customer_id=%ff": "unknown_customer"} {
		if r := gate(ts, ingest, query); r.status != 200 || flowStr(r.body, "reason") != want {
			t.Errorf("%q: %d %s, want 200 %s", query, r.status, r.raw, want)
		}
	}
	if r := gate(ts, otherMode, "?external_customer_id="+url.QueryEscape(ext)).want(t, 200, "the other mode"); flowStr(r.body, "reason") != "unknown_customer" {
		t.Errorf("asked in the other mode: %s", r.raw)
	}
	if r := gate(ts, ingest, "?customer_id=acme"); r.status != 422 || r.errCode() != "validation_error" {
		t.Errorf("a misspelled parameter: %d %s, want 422 validation_error", r.status, r.raw)
	}
}

// gateOnTwoServers asks the gate about the rig's customer at an instant, on the
// rig's server and on a second one over its database, and checks what is left.
func gateOnTwoServers(r *lagRig) func(when string, at time.Time, cents int64) {
	first, replica := r.srv, NewServer(r.db, r.clk, nil)
	return func(when string, at time.Time, cents int64) {
		r.t.Helper()
		for i, srv := range []*Server{first, replica} {
			r.srv = srv
			got := r.must(http.MethodGet, "/v1/gate?external_customer_id="+r.custExt, at, nil, http.StatusOK)
			r.srv = first
			if fmt.Sprint(got["estimated_remaining_cents"]) != fmt.Sprint(cents) {
				r.t.Errorf("%s, server %d: %v, want %d left", when, i+1, got, cents)
			}
		}
	}
}

func gateMarks(r *lagRig) gate.Marks {
	r.t.Helper()
	m, err := gate.NewPostgresStore(r.db).Marks(postgres.WithLivemode(r.t.Context(), true), r.tenantID, r.custExt)
	if err != nil {
		r.t.Fatal(err)
	}
	return m
}

// A period's invoice that waits to draw the credit changes with no other mark
// when a void takes it away. The customer had no credit at the close, so the
// invoice is queued, and is granted some after it.
func TestGate_OnlyTheDrawsChange(t *testing.T) {
	r := newLagRig(t)
	expect := gateOnTwoServers(r)
	r.ingest(lagP0.AddDate(0, 0, 1), 2000)
	closed := lagB.Add(2 * time.Hour)
	if n := r.run(closed); n != 1 {
		t.Fatalf("%d invoices at the close, want 1", n)
	}
	inv := r.invoices()[0].id
	r.must(http.MethodPost, "/v1/credits/grant", closed, map[string]any{"customer_id": r.custID, "currency": "USD", "amount_cents": 20000, "description": "prepaid"}, http.StatusCreated)
	expect("the invoice waits to draw its 2000", closed, 18000)
	for _, step := range []struct {
		name, path string
		body       any
		status     int
		left       int64
	}{
		{"its void", "/v1/invoices/" + inv + "/void", nil, http.StatusOK, 20000},
	} {
		before := gateMarks(r)
		r.must(http.MethodPost, step.path, closed, step.body, step.status)
		after := gateMarks(r)
		draws := after.Draws
		if after.Draws = before.Draws; after != before || draws == before.Draws {
			t.Errorf("%s: marks %+v became %+v with draws %q, want only the draws changed", step.name, before, after, draws)
		}
		expect(step.name, closed, step.left)
	}
}

// liveParts is the customer's USD credit, part by part, as the live read and
// the public cost page give it.
type liveParts struct{ balance, waiting, unbilled, left, pastZero int64 }

// oneFigure checks the rig's customer's USD credit on the live read and the
// public cost page (token), part by part, and on the gate, which gives what is
// left and past zero, or no figure when the customer has no plan. Each read is
// at the instant given.
func oneFigure(r *lagRig, token string) func(when string, at time.Time, want liveParts, plan bool) {
	return func(when string, at time.Time, want liveParts, plan bool) {
		r.t.Helper()
		usd := func(list any) liveParts {
			for _, e := range list.([]any) {
				if m := e.(map[string]any); m["currency"] == "USD" {
					c := func(k string) int64 { return int64(m[k].(float64)) }
					return liveParts{c("balance_cents"), c("waiting_for_credit_cents"), c("unbilled_usage_cents"), c("estimated_remaining_cents"), c("past_zero_cents")}
				}
			}
			return liveParts{}
		}
		live := usd(r.must(http.MethodGet, "/v1/credits/balance/"+r.custID+"/live", at, nil, http.StatusOK)["balances"])
		page := usd(r.must(http.MethodGet, "/v1/public/cost-dashboard/"+token, at, nil, http.StatusOK)["credits"])
		if live != want || page != want {
			r.t.Errorf("%s: live %+v, page %+v, want %+v", when, live, page, want)
		}
		g := r.must(http.MethodGet, "/v1/gate?external_customer_id="+r.custExt, at, nil, http.StatusOK)
		figure := fmt.Sprint(g["estimated_remaining_cents"], " ", g["past_zero_cents"])
		if wantFigure := fmt.Sprint(want.left, " ", want.pastZero); plan && figure != wantFigure || !plan && (g["reason"] != "no_plan" || figure != "<nil> <nil>") {
			r.t.Errorf("%s: the gate answered %v, want %s left and past zero, a plan: %v", when, g, wantFigure, plan)
		}
	}
}

// The live read and the public cost page give the gate's figure. The usage
// invoice still to draw the credit comes off it, before and after a top-up,
// until its collection draws the credit. Past zero is how far the customer has
// gone beyond their credit.
//
// Mutation: leave the waiting invoice out of liveCurrency's sum, as the live
// read did before, and all three say 4500 left after the top-up, not 2500.
func TestGate_PageAndLiveGiveTheGatesFigure(t *testing.T) {
	r := newLagRig(t)
	token := r.must(http.MethodPost, "/v1/customers/"+r.custID+"/rotate-cost-dashboard-token", lagP0, nil, http.StatusOK)["token"].(string)
	expect := oneFigure(r, token)
	r.ingest(lagP0.AddDate(0, 0, 1), 2000)
	closed := lagB.Add(2 * time.Hour)
	if n := r.run(closed); n != 1 {
		t.Fatalf("%d invoices at the close, want 1", n)
	}
	r.ingest(closed, 500)
	at := closed.Add(time.Hour)
	expect("the invoice waits for its 2000, with 500 of usage since", at, liveParts{waiting: 2000, unbilled: 500, pastZero: 2500}, true)

	topup := r.must(http.MethodPost, "/v1/invoices", at, map[string]any{
		"customer_id": r.custID,
		"line_items":  []map[string]any{{"description": "Prepaid credit", "quantity": 1, "unit_amount_cents": 5000, "commit_granted_cents": 5000}},
	}, http.StatusCreated)["id"].(string)
	r.must(http.MethodPost, "/v1/invoices/"+topup+"/record-payment", at, map[string]any{"note": "Wire"}, http.StatusOK)
	expect("a top-up of 5000", at, liveParts{balance: 5000, waiting: 2000, unbilled: 500, left: 2500}, true)

	r.must(http.MethodPost, "/v1/invoices/"+r.invoices()[0].id+"/collect", at, nil, http.StatusOK)
	expect("the invoice's collection drew its 2000", at, liveParts{balance: 3000, unbilled: 500, left: 2500}, true)
}

// With no plan the gate gives no figure, and the live read and the cost page
// still take off the plan's invoice that waits for credit.
func TestGate_NoPlanStillTakesOffTheWaitingInvoice(t *testing.T) {
	r := newLagRig(t)
	token := r.must(http.MethodPost, "/v1/customers/"+r.custID+"/rotate-cost-dashboard-token", lagP0, nil, http.StatusOK)["token"].(string)
	expect := oneFigure(r, token)
	r.ingest(lagP0.AddDate(0, 0, 1), 2000)
	closed := lagB.Add(2 * time.Hour)
	if n := r.run(closed); n != 1 {
		t.Fatalf("%d invoices at the close, want 1", n)
	}
	r.cancelNow(closed)
	expect("the plan ended with the invoice waiting", closed, liveParts{waiting: 2000, pastZero: 2000}, false)

	r.must(http.MethodPost, "/v1/credits/grant", closed, map[string]any{"customer_id": r.custID, "currency": "USD", "amount_cents": 5000, "description": "prepaid"}, http.StatusCreated)
	expect("credit granted", closed, liveParts{balance: 5000, waiting: 2000, left: 3000}, false)
}

// A price change from now (ADR-130 §4, amendment 2026-12-08) shows on the
// next ask: it changes the subscription's mark, so the held figure is read
// again. A write dates its version by the database's clock, so the version
// and the plan's from_now instant are written with SQL at the test's instant,
// as the price writer writes them.
//
// Mutation: leave the plan's from_now instant out of the mark, and the
// second ask answers the held 18000.
func TestGate_FromNowPriceChange(t *testing.T) {
	r := newLagRigGranted(t, 20000)
	expect := gateOnTwoServers(r)
	at := lagP0.AddDate(0, 0, 10)
	r.ingest(lagP0.AddDate(0, 0, 1), 2000)
	expect("before the change", at, 18000)

	before := gateMarks(r)
	r.exec(`INSERT INTO plan_price_versions (tenant_id, price_id, valid_from, unit_amount_cents, from_now)
		SELECT tenant_id, id, $2, 3, true FROM plan_prices WHERE plan_id = $1`, r.planA, lagP0.Add(12*time.Hour))
	r.exec(`UPDATE plans SET latest_from_now_at = $2 WHERE id = $1`, r.planA, lagP0.Add(12*time.Hour))
	after := gateMarks(r)
	subs := after.Subscriptions
	if after.Subscriptions = before.Subscriptions; after != before || subs == before.Subscriptions {
		t.Errorf("marks %+v became %+v with subscriptions %q, want only the subscriptions changed", before, after, subs)
	}
	expect("after the change", at, 20000-3*2000)
}

// A period's close shows on the next ask: the close's invoice draws the
// credit, and the usage it bills is not counted again.
func TestGate_PeriodClose(t *testing.T) {
	r := newLagRigGranted(t, 20000)
	expect := gateOnTwoServers(r)
	at := lagP0.AddDate(0, 0, 10)
	r.ingest(lagP0.AddDate(0, 0, 1), 2000)
	expect("in the period", at, 18000)

	closed := lagB.Add(2 * time.Hour)
	if n := r.run(closed); n != 1 {
		t.Fatalf("%d invoices at the close, want 1", n)
	}
	if s := r.sub(); s.PlanID != r.planA || s.Status != domain.SubscriptionActive {
		t.Fatalf("after the close: plan %s %s, want plan A active", s.PlanID, s.Status)
	}
	expect("after the close", closed, 18000) // 20000 - 2000 of usage, counted once

	// A close also moves the ledger and the draws, so each of a subscription's
	// own marks is changed alone, by raw SQL.
	for _, change := range []string{
		"plan_id = '" + r.planC + "'", "current_billing_period_start = current_billing_period_start + interval '1 day'",
		"current_billing_period_end = current_billing_period_end + interval '1 day'",
	} {
		before := gateMarks(r)
		r.exec(`UPDATE subscriptions SET `+change+` WHERE id = $1`, r.subID)
		if gateMarks(r) == before {
			t.Errorf("%s: the marks are the same", change)
		}
	}
}

// The gate takes a name as ingest does: with spaces around it, it is the same
// customer, by the LiteLLM route and by the usage route. A gateway that asks
// about the name it reports asks about the customer it bills.
func TestGate_TakesANameAsIngestDoes(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ts := httptest.NewServer(NewServer(db, clock.Real(), nil))
	t.Cleanup(ts.Close)
	secret := createAPIKeyWithMode(t, db, testutil.CreateTestTenant(t, db, "Gate names"), false)
	do := func(status int, method, path string, body any) map[string]any {
		t.Helper()
		return flowDo(t, ts, method, path, flowReq{bearer: secret, body: body}).want(t, status, method+" "+path).body
	}
	do(201, "POST", "/v1/meters", map[string]any{"event_name": litellm.EventNameTokens, "name": "Tokens", "unit": "tokens"})
	cust := flowStr(do(201, "POST", "/v1/customers", map[string]any{"external_id": "acme", "display_name": "Acme"}), "id")
	for i, c := range []struct {
		name  string
		known bool
	}{{"acme", true}, {" acme ", true}, {"acme\t", true}, {"\nacme", true}, {" acme ", true}, {"ac me", false}} {
		gate := do(200, "GET", "/v1/gate?external_customer_id="+url.QueryEscape(c.name), nil)
		if got := flowStr(gate, "reason") != "unknown_customer"; got != c.known {
			t.Errorf("%q: the gate answers %v, want known %v", c.name, gate, c.known)
		}
		call := litellmCall(fmt.Sprintf("name-%d", i), c.name, time.Now().UTC(), 10, 5)
		delete(call, "user")
		call["end_user"] = c.name // where a proxy puts it
		if spend := do(200, "POST", "/v1/integrations/litellm/spend", call); (flowInt(spend, "accepted") > 0) != c.known {
			t.Errorf("%q: the LiteLLM route answers %v, want known %v", c.name, spend, c.known)
		}
		event := map[string]any{"external_customer_id": c.name, "event_name": litellm.EventNameTokens, "quantity": "1", "idempotency_key": fmt.Sprintf("name-%d", i)}
		r := flowDo(t, ts, "POST", "/v1/usage-events", flowReq{bearer: secret, body: event})
		if (r.status == 201) != c.known || c.known && flowStr(r.body, "customer_id") != cust {
			t.Errorf("%q: the usage route answers %d %s, want known %v", c.name, r.status, r.raw, c.known)
		}
	}
}
