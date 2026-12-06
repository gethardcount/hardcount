package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// A subscription is on one plan. These tests drive the routes that name it
// through the real server (the close-lag rig): the create takes plan_id, and
// a read carries plan_id. The 404s of the item routes these replace are in
// TestRemovedRoutes.

// errParam reads the param of an error answer.
func errParam(raw []byte) string {
	var body struct {
		Error struct {
			Param string `json:"param"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &body)
	return body.Error.Param
}

// wantPlanFields fails unless sub (a subscription as the API sends it) is on
// planID and carries no items.
func wantPlanFields(t *testing.T, what string, sub map[string]any, planID string) {
	t.Helper()
	if got := flowStr(sub, "plan_id"); got != planID {
		t.Errorf("%s: plan_id = %q, want %q", what, got, planID)
	}
	if v, ok := sub["items"]; ok {
		t.Errorf("%s: carries items %v, want none", what, v)
	}
}

// TestE2E_SubscriptionCreate_TakesPlanIDNotItems: the create takes the plan
// as plan_id. A body with items, the earlier shape, is a 422 naming items
// even beside a plan_id, so a client still sending items learns it at once
// instead of getting a subscription on part of what it asked for; a body
// with neither is a 422 naming plan_id. Nothing is written for a refused
// create. The accepted create answers the subscription on its plan, with no
// items, and opens one billing interval on that plan.
func TestE2E_SubscriptionCreate_TakesPlanIDNotItems(t *testing.T) {
	r := newLagRigBare(t, "in_advance", 0)
	body := func(code string, extra map[string]any) map[string]any {
		b := map[string]any{"code": code, "display_name": code, "customer_id": r.custID}
		for k, v := range extra {
			b[k] = v
		}
		return b
	}
	refused := []struct {
		name, param string
		body        map[string]any
	}{
		{"items alone", "items", body("items-alone", map[string]any{
			"items": []map[string]any{{"plan_id": r.planA}},
		})},
		{"items beside plan_id", "items", body("items-and-plan", map[string]any{
			"plan_id": r.planA, "items": []map[string]any{{"plan_id": r.planC}},
		})},
		{"no plan", "plan_id", body("no-plan", nil)},
	}
	for _, tc := range refused {
		code, raw := r.do(http.MethodPost, "/v1/subscriptions", lagP0, tc.body)
		if code != http.StatusUnprocessableEntity || errParam(raw) != tc.param {
			t.Errorf("%s: %d %s, want 422 naming %s", tc.name, code, raw, tc.param)
		}
	}
	if subs, invs := r.customerCounts(); subs != 0 || invs != 0 {
		t.Fatalf("refused creates wrote %d subscriptions and %d invoices, want none", subs, invs)
	}

	sub := r.must(http.MethodPost, "/v1/subscriptions", lagP0, body("on-plan-a", map[string]any{"plan_id": r.planA}), http.StatusCreated)
	wantPlanFields(t, "create answer", sub, r.planA)
	subID := flowStr(sub, "id")
	if n := flowCount(t, r.db, `SELECT count(*) FROM billing_intervals
		WHERE subscription_id = $1 AND plan_id = $2 AND starts_at = $3 AND ends_at IS NULL`, subID, r.planA, lagP0); n != 1 {
		t.Errorf("billing intervals open on plan_a from %v: %d, want 1", lagP0, n)
	}
	if n := flowCount(t, r.db, `SELECT count(*) FROM billing_intervals WHERE subscription_id = $1`, subID); n != 1 {
		t.Errorf("billing intervals: %d, want 1", n)
	}
}

// TestE2E_SubscriptionRead_CarriesThePlanNotItems: GET of one subscription
// and the list carry plan_id and no items.
func TestE2E_SubscriptionRead_CarriesThePlanNotItems(t *testing.T) {
	r := newLagRig(t, "in_advance")
	at := lagP0.Add(5 * 24 * time.Hour)
	page := r.must(http.MethodGet, "/v1/subscriptions?customer_id="+r.custID, at, nil, http.StatusOK)
	data := flowList(page, "data")
	if len(data) != 1 {
		t.Fatalf("list: %d subscriptions, want 1", len(data))
	}
	wantPlanFields(t, "list", data[0], r.planA)
	wantPlanFields(t, "GET", r.must(http.MethodGet, "/v1/subscriptions/"+r.subID, at, nil, http.StatusOK), r.planA)
}
