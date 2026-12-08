package api

import (
	"context"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/webhook"
)

// TestRemovedRoutes_AnswerNotFound pins removed operations. Most have a kept
// operation that does the same job (simplification audit B2), so the router
// serves only that one.
//
// Each case calls the removed operation with ids that exist, so a handler
// that is still mounted would answer it, and checks that the router answers
// 404 itself: code route_not_found, not a handler's not_found.
// Each case also calls a kept operation with the same ids, the replacement
// where there is one, and expects it to answer, so a router that refuses
// everything cannot pass.
func TestRemovedRoutes_AnswerNotFound(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ts := httptest.NewServer(NewServer(db, clock.Real(), nil))
	defer ts.Close()

	tenantID := testutil.CreateTestTenant(t, db, "Removed Routes Co")
	key := createAPIKeyWithMode(t, db, tenantID, false)
	call := func(method, path string, body any) flowResp {
		t.Helper()
		return flowDo(t, ts, method, path, flowReq{bearer: key, body: body})
	}

	meterID := flowStr(call("POST", "/v1/meters", map[string]any{
		"event_name": "removed_calls", "name": "Removed calls", "unit": "call",
	}).want(t, 201, "create meter").body, "id")
	plan := call("POST", "/v1/plans", map[string]any{
		"code": "removed-plan", "name": "Removed Plan", "currency": "USD",
		"prices": []map[string]any{{"meter_id": meterID, "unit_amount_cents": "10"}},
	}).want(t, 201, "create plan").body
	planID := flowStr(plan, "id")
	priceID := flowStr(flowList(plan, "prices")[0], "id")
	customerID := flowStr(call("POST", "/v1/customers", map[string]any{
		"external_id": "removed-cust", "display_name": "Removed Routes Customer",
		"email": "billing@removed.test",
	}).want(t, 201, "create customer").body, "id")
	call("POST", "/v1/customers/"+customerID+"/plan", map[string]any{"plan_id": planID}).want(t, 200, "set the plan")
	subID := flowStr(flowList(call("GET", "/v1/subscriptions?customer_id="+customerID+"&status=active", nil).want(t, 200, "list subscriptions").body, "data")[0], "id")
	// A second plan to name in a plan change, and an item id: a
	// subscription has no items, so no id names one.
	otherPlanID := flowStr(call("POST", "/v1/plans", map[string]any{
		"code": "removed-plan-2", "name": "Removed Plan 2", "currency": "USD",
		"prices": []map[string]any{},
	}).want(t, 201, "create the second plan").body, "id")
	const itemID = "hc_si_3f9c0e2a1b4d5c6e7f8a9b0c"
	// No row holds a customer price override any more, so no id names one.
	const overrideID = "hc_cpo_daof442q3gpgqfoq5cag"
	// An unpaid invoice for the payment retry cases. No row holds a retry run
	// or policy any more, so no id names one.
	unpaidID := flowStr(call("POST", "/v1/invoices", map[string]any{
		"customer_id": customerID,
		"line_items":  []map[string]any{{"description": "Unpaid service", "quantity": 1, "unit_amount_cents": 4200}},
	}).want(t, 201, "create invoice").body, "id")
	call("POST", "/v1/invoices/"+unpaidID+"/finalize", nil).want(t, 200, "finalize")
	const runID = "hc_drun_x"

	// An outbound event for the two webhook cases. Events reach the table
	// through the outbox worker, which this server does not run, so the
	// test writes one the way the webhook package's own tests do.
	event, err := webhook.NewPostgresStore(db).CreateEvent(postgres.WithLivemode(context.Background(), false), tenantID,
		domain.WebhookEvent{EventType: "customer.created", Payload: map[string]any{"customer_id": customerID}})
	if err != nil {
		t.Fatalf("create webhook event: %v", err)
	}
	eventID := event.ID

	cases := []struct {
		name             string
		method, path     string
		body             any
		keptMethod, kept string
		keptBody         any
		// keptNeedsStripe: the kept operation calls Stripe, which this test
		// does not connect, so it answers an error instead of 2xx.
		keptNeedsStripe bool
		// methodGone: the path still serves other methods, so the removed
		// one answers the router's 405 instead of its 404.
		methodGone bool
	}{
		{
			name:   "legacy checkout setup",
			method: "POST", path: "/v1/checkout/setup",
			body:       map[string]any{"customer_id": customerID},
			keptMethod: "POST", kept: "/v1/customers/" + customerID + "/payment-methods/setup-session",
			keptBody: map[string]any{}, keptNeedsStripe: true,
		},
		{
			name:   "legacy checkout status",
			method: "GET", path: "/v1/checkout/status/" + customerID,
			keptMethod: "GET", kept: "/v1/customers/" + customerID + "/payment-methods",
		},
		{
			name:   "legacy event deliveries",
			method: "GET", path: "/v1/webhook-endpoints/events/" + eventID + "/deliveries",
			keptMethod: "GET", kept: "/v1/webhook_events/" + eventID + "/deliveries",
		},
		{
			name:   "legacy event replay",
			method: "POST", path: "/v1/webhook-endpoints/events/" + eventID + "/replay",
			body:       map[string]any{},
			keptMethod: "POST", kept: "/v1/webhook_events/" + eventID + "/replay",
			keptBody: map[string]any{},
		},
		{
			name:   "webhook event stream",
			method: "GET", path: "/v1/webhook_events/stream",
			keptMethod: "GET", kept: "/v1/webhook-endpoints/events",
		},
		{
			name:   "customer invoice sub-list",
			method: "GET", path: "/v1/customers/" + customerID + "/invoices",
			keptMethod: "GET", kept: "/v1/invoices?customer_id=" + customerID,
		},
		{
			name:   "customer subscription sub-list",
			method: "GET", path: "/v1/customers/" + customerID + "/subscriptions",
			keptMethod: "GET", kept: "/v1/subscriptions?customer_id=" + customerID,
		},
		{
			name:   "usage summary",
			method: "GET", path: "/v1/usage-summary/" + customerID,
			keptMethod: "GET", kept: "/v1/usage-events/aggregate?customer_id=" + customerID,
		},
		{
			name:   "billing preview",
			method: "GET", path: "/v1/billing/preview/" + subID,
			keptMethod: "POST", kept: "/v1/invoices/create_preview",
			keptBody: map[string]any{"customer_id": customerID, "subscription_id": subID},
		},
		// ADR-130: usage prices belong to the plan.
		{
			name:   "rating rules",
			method: "POST", path: "/v1/rating-rules",
			body:       map[string]any{"rule_key": "calls", "name": "Calls", "mode": "per_unit", "currency": "USD", "unit_amount_cents": "1"},
			keptMethod: "POST", kept: "/v1/plans/" + planID + "/prices",
			keptBody: map[string]any{"meter_id": meterID, "dimension_match": map[string]any{"region": "eu"}, "unit_amount_cents": "2"},
		},
		{
			name:   "meter pricing rules",
			method: "GET", path: "/v1/meters/" + meterID + "/pricing-rules",
			keptMethod: "GET", kept: "/v1/plans/" + planID + "/prices",
		},
		{
			name:   "all meter pricing rules",
			method: "GET", path: "/v1/meter-pricing-rules",
			keptMethod: "GET", kept: "/v1/plans/" + planID + "/prices",
		},
		// Hardcount no longer retries failed payments: nothing replaces the
		// runs, their totals or the policy. A declined invoice waits for
		// Collect payment, a recorded payment or a void. The kept call reads
		// the invoice.
		{
			name:   "dunning runs list",
			method: "GET", path: "/v1/dunning/runs?invoice_id=" + unpaidID,
			keptMethod: "GET", kept: "/v1/invoices/" + unpaidID,
		},
		{
			name:   "dunning run",
			method: "GET", path: "/v1/dunning/runs/" + runID,
			keptMethod: "GET", kept: "/v1/invoices/" + unpaidID,
		},
		{
			name:   "dunning run resolve",
			method: "POST", path: "/v1/dunning/runs/" + runID + "/resolve",
			body:       map[string]any{"resolution": "invoice_voided"},
			keptMethod: "GET", kept: "/v1/invoices/" + unpaidID,
		},
		{
			name:   "dunning stats",
			method: "GET", path: "/v1/dunning/stats",
			keptMethod: "GET", kept: "/v1/invoices/" + unpaidID,
		},
		{
			name:   "dunning policy",
			method: "GET", path: "/v1/dunning/policy",
			keptMethod: "GET", kept: "/v1/invoices/" + unpaidID,
		},
		{
			name:   "dunning policy set",
			method: "PUT", path: "/v1/dunning/policy",
			body:       map[string]any{"enabled": true, "retry_days": []int{3}},
			keptMethod: "GET", kept: "/v1/invoices/" + unpaidID,
		},
		{
			name:   "dunning policies list",
			method: "GET", path: "/v1/dunning/policies",
			keptMethod: "GET", kept: "/v1/invoices/" + unpaidID,
		},
		{
			name:   "dunning policy create",
			method: "POST", path: "/v1/dunning/policies",
			body:       map[string]any{"name": "Second", "enabled": true, "retry_days": []int{3}},
			keptMethod: "GET", kept: "/v1/invoices/" + unpaidID,
		},
		{
			name:   "dunning policy by id",
			method: "GET", path: "/v1/dunning/policies/hc_dpol_x",
			keptMethod: "GET", kept: "/v1/invoices/" + unpaidID,
		},
		{
			name:   "dunning policy patch",
			method: "PATCH", path: "/v1/dunning/policies/hc_dpol_x",
			body:       map[string]any{"enabled": false},
			keptMethod: "GET", kept: "/v1/invoices/" + unpaidID,
		},
		{
			name:   "dunning policy delete",
			method: "DELETE", path: "/v1/dunning/policies/hc_dpol_x",
			keptMethod: "GET", kept: "/v1/invoices/" + unpaidID,
		},
		{
			name:   "dunning policy set-default",
			method: "POST", path: "/v1/dunning/policies/hc_dpol_x/set-default",
			keptMethod: "GET", kept: "/v1/invoices/" + unpaidID,
		},
		// A subscription bills from its creation, so nothing replaces the
		// trial operations. The kept call reads the subscription they name.
		{
			name:   "subscription end trial",
			method: "POST", path: "/v1/subscriptions/" + subID + "/end-trial",
			keptMethod: "GET", kept: "/v1/subscriptions/" + subID,
		},
		{
			name:   "subscription extend trial",
			method: "POST", path: "/v1/subscriptions/" + subID + "/extend-trial",
			body:       map[string]any{"trial_end": "2026-12-01T00:00:00Z"},
			keptMethod: "GET", kept: "/v1/subscriptions/" + subID,
		},
		// A subscription's items are set when it is created: nothing
		// replaces adding one. The kept call reads the subscription.
		{
			name:   "subscription add item",
			method: "POST", path: "/v1/subscriptions/" + subID + "/items",
			body:       map[string]any{"plan_id": planID},
			keptMethod: "GET", kept: "/v1/subscriptions/" + subID,
		},
		// A subscription holds one plan, and its plan does not change at a
		// period's end: nothing replaces an item's plan change, scheduling a
		// plan change or canceling one. The kept call reads the
		// subscription.
		{
			name:   "subscription item plan change",
			method: "PATCH", path: "/v1/subscriptions/" + subID + "/items/" + itemID,
			body:       map[string]any{"new_plan_id": otherPlanID},
			keptMethod: "GET", kept: "/v1/subscriptions/" + subID,
		},
		{
			name:   "subscription item pending change cancel",
			method: "DELETE", path: "/v1/subscriptions/" + subID + "/items/" + itemID + "/pending-change",
			keptMethod: "GET", kept: "/v1/subscriptions/" + subID,
		},
		{
			name:   "subscription scheduled plan change",
			method: "POST", path: "/v1/subscriptions/" + subID + "/schedule-plan-change",
			body:       map[string]any{"plan_id": otherPlanID},
			keptMethod: "GET", kept: "/v1/subscriptions/" + subID,
		},
		{
			name:   "subscription scheduled plan change cancel",
			method: "DELETE", path: "/v1/subscriptions/" + subID + "/scheduled-plan-change",
			keptMethod: "GET", kept: "/v1/subscriptions/" + subID,
		},
		{
			name:   "subscription remove item",
			method: "DELETE", path: "/v1/subscriptions/" + subID + "/items/" + itemID,
			keptMethod: "GET", kept: "/v1/subscriptions/" + subID,
		},
		// A cancel takes effect at once: nothing replaces scheduling one for
		// the period's end or clearing it. The kept call reads the
		// subscription.
		{
			name:   "subscription schedule cancel",
			method: "POST", path: "/v1/subscriptions/" + subID + "/schedule-cancel",
			keptMethod: "GET", kept: "/v1/subscriptions/" + subID,
		},
		{
			name:   "subscription clear scheduled cancel",
			method: "DELETE", path: "/v1/subscriptions/" + subID + "/scheduled-cancel",
			keptMethod: "GET", kept: "/v1/subscriptions/" + subID,
		},
		// Every finalized invoice is collected: nothing replaces pausing or
		// resuming a subscription's collection. The kept call reads the
		// subscription.
		{
			name:   "subscription pause collection",
			method: "PUT", path: "/v1/subscriptions/" + subID + "/pause-collection",
			body:       map[string]any{"behavior": "keep_as_draft"},
			keptMethod: "GET", kept: "/v1/subscriptions/" + subID,
		},
		{
			name:   "subscription resume collection",
			method: "DELETE", path: "/v1/subscriptions/" + subID + "/pause-collection",
			keptMethod: "GET", kept: "/v1/subscriptions/" + subID,
		},
		// A customer pays its plan's prices: nothing replaces a customer
		// price override. The kept call reads the plan's prices.
		{
			name:   "price override create",
			method: "POST", path: "/v1/price-overrides",
			body:       map[string]any{"customer_id": customerID, "price_id": priceID, "mode": "per_unit", "unit_amount_cents": "5"},
			keptMethod: "GET", kept: "/v1/plans/" + planID + "/prices",
		},
		{
			name:   "price override list",
			method: "GET", path: "/v1/price-overrides?customer_id=" + customerID,
			keptMethod: "GET", kept: "/v1/plans/" + planID + "/prices",
		},
		{
			name:   "price override end",
			method: "DELETE", path: "/v1/price-overrides/" + overrideID,
			keptMethod: "GET", kept: "/v1/plans/" + planID + "/prices",
		},
		// A customer has one plan, set and ended on the customer. The kept
		// calls give the customer the plan they have, which changes nothing,
		// and end it, which is last: the cases above read the subscription.
		{
			name:   "subscription create",
			method: "POST", path: "/v1/subscriptions",
			body:       map[string]any{"code": "removed-sub-2", "display_name": "Removed 2", "customer_id": customerID, "plan_id": planID},
			keptMethod: "POST", kept: "/v1/customers/" + customerID + "/plan",
			keptBody: map[string]any{"plan_id": planID}, methodGone: true,
		},
		{
			name:   "subscription cancel",
			method: "POST", path: "/v1/subscriptions/" + subID + "/cancel",
			keptMethod: "DELETE", kept: "/v1/customers/" + customerID + "/plan",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := call(tc.method, tc.path, tc.body)
			wantStatus, wantCode := 404, "route_not_found"
			if tc.methodGone {
				wantStatus, wantCode = 405, "method_not_allowed"
			}
			if got.status != wantStatus || got.errCode() != wantCode {
				t.Errorf("%s %s = %d %q, want the router's %d %s: the operation was removed", tc.method, tc.path, got.status, got.raw, wantStatus, wantCode)
			}
			kept := call(tc.keptMethod, tc.kept, tc.keptBody)
			switch {
			case tc.keptNeedsStripe:
				// A handler answered with its own error, not the router's
				// 404 route_not_found or 405 method_not_allowed.
				if kept.status == 404 || kept.status == 405 || kept.errCode() == "" {
					t.Errorf("kept %s %s = %d %s, want its handler's error", tc.keptMethod, tc.kept, kept.status, kept.raw)
				}
			case kept.status/100 != 2:
				t.Errorf("kept %s %s = %d %s, want 2xx", tc.keptMethod, tc.kept, kept.status, kept.raw)
			}
		})
	}

	// The removed plan-change calls changed nothing: the subscription is
	// still on its plan.
	read := call("GET", "/v1/subscriptions/"+subID, nil).want(t, 200, "read subscription").body
	if flowStr(read, "plan_id") != planID {
		t.Errorf("subscription plan_id=%q, want %q", flowStr(read, "plan_id"), planID)
	}

	// A customer is no longer assigned a dunning policy: the field is one the
	// customer update does not take.
	assign := call("PATCH", "/v1/customers/"+customerID, map[string]any{"dunning_policy_id": "hc_dpol_x"})
	if assign.status != 422 || flowStr(assign.body, "error", "param") != "dunning_policy_id" {
		t.Errorf("PATCH customer with dunning_policy_id = %d %s, want 422 naming dunning_policy_id", assign.status, assign.raw)
	}
}

// TestKeptEventDeliveries_AnswersTheCHANGELOGNames pins the two answers of
// GET /v1/webhook_events/{id}/deliveries that the removed
// GET /v1/webhook-endpoints/events/{id}/deliveries did not give, which the
// CHANGELOG's Removed entry names. The removed route listed deliveries for
// the id as given, with no event lookup:
//   - an unknown id, or another tenant's, answered 200 with an empty list;
//     the kept route answers 404;
//   - a replay's id listed only that replay's deliveries; the kept route
//     answers for the original event and every replay of it.
func TestKeptEventDeliveries_AnswersTheCHANGELOGNames(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ts := httptest.NewServer(NewServer(db, clock.Real(), nil))
	defer ts.Close()

	tenantID := testutil.CreateTestTenant(t, db, "Kept Deliveries Co")
	key := createAPIKeyWithMode(t, db, tenantID, false)
	otherTenantID := testutil.CreateTestTenant(t, db, "Kept Deliveries Other Co")

	ctx := postgres.WithLivemode(context.Background(), false)
	store := webhook.NewPostgresStore(db)
	ep, err := store.CreateEndpoint(ctx, tenantID, domain.WebhookEndpoint{
		URL: "https://example.test/hook", Events: []string{"*"}, Active: true, Secret: "whsec_test",
	})
	if err != nil {
		t.Fatalf("create endpoint: %v", err)
	}
	root, err := store.CreateEvent(ctx, tenantID, domain.WebhookEvent{EventType: "customer.created", Payload: map[string]any{"customer_id": "hc_cus_1"}})
	if err != nil {
		t.Fatalf("create event: %v", err)
	}
	rootDeliveries, err := store.CreateDeliveriesForEvent(ctx, tenantID, root.ID, []string{ep.ID}, time.Minute)
	if err != nil {
		t.Fatalf("create root delivery: %v", err)
	}
	clone, err := store.CreateReplayEvent(ctx, tenantID, root.ID)
	if err != nil {
		t.Fatalf("create replay: %v", err)
	}
	cloneDeliveries, err := store.CreateDeliveriesForEvent(ctx, tenantID, clone.ID, []string{ep.ID}, time.Minute)
	if err != nil {
		t.Fatalf("create replay delivery: %v", err)
	}
	otherEvent, err := store.CreateEvent(ctx, otherTenantID, domain.WebhookEvent{EventType: "customer.created", Payload: map[string]any{}})
	if err != nil {
		t.Fatalf("create other tenant's event: %v", err)
	}

	get := func(id string) flowResp {
		t.Helper()
		return flowDo(t, ts, "GET", "/v1/webhook_events/"+id+"/deliveries", flowReq{bearer: key})
	}

	for name, id := range map[string]string{
		"unknown id":             "hc_whe_doesnotexist",
		"another tenant's event": otherEvent.ID,
	} {
		t.Run(name, func(t *testing.T) {
			got := get(id)
			if got.status != 404 || got.errCode() != "not_found" {
				t.Errorf("GET deliveries for %s = %d %s, want 404 not_found", name, got.status, got.raw)
			}
		})
	}

	t.Run("a replay's id answers for the whole chain", func(t *testing.T) {
		got := get(clone.ID).want(t, 200, "deliveries for a replay's id")
		if rootID := flowStr(got.body, "root_event_id"); rootID != root.ID {
			t.Errorf("root_event_id = %q, want the original event %q", rootID, root.ID)
		}
		rows, _ := got.body["deliveries"].([]any)
		var ids []string
		for _, r := range rows {
			row, _ := r.(map[string]any)
			ids = append(ids, flowStr(row, "id"))
		}
		want := []string{rootDeliveries[0].ID, cloneDeliveries[0].ID}
		if !slices.Equal(ids, want) {
			t.Errorf("delivery ids = %v, want the original's then the replay's %v", ids, want)
		}
	})
}
