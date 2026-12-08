package api

import (
	"net/http"
	"testing"
	"time"
)

// A subscription is on one plan. This test drives the routes that name it
// through the real server (the close-lag rig): a read carries plan_id. The
// 404s of the item routes it replaces are in TestRemovedRoutes.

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

// TestE2E_SubscriptionRead_CarriesThePlanNotItems: GET of one subscription
// and the list carry plan_id and no items.
func TestE2E_SubscriptionRead_CarriesThePlanNotItems(t *testing.T) {
	r := newLagRig(t)
	at := lagP0.Add(5 * 24 * time.Hour)
	page := r.must(http.MethodGet, "/v1/subscriptions?customer_id="+r.custID, at, nil, http.StatusOK)
	data := flowList(page, "data")
	if len(data) != 1 {
		t.Fatalf("list: %d subscriptions, want 1", len(data))
	}
	wantPlanFields(t, "list", data[0], r.planA)
	wantPlanFields(t, "GET", r.must(http.MethodGet, "/v1/subscriptions/"+r.subID, at, nil, http.StatusOK), r.planA)
}
