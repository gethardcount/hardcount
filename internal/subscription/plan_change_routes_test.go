package subscription

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
)

// planChangeRig is a memStore subscription on plan_old over the pro* window,
// served by the handler's own router, with plan_old and plan_new readable.
type planChangeRig struct {
	store *memStore
	srv   http.Handler
	subID string
}

func newPlanChangeRig(t *testing.T) *planChangeRig {
	t.Helper()
	store := newMemStore()
	subID := seedSubAt(t, store, "t1", "cus_1", "plan_old", proPeriodStart, proPeriodEnd)
	svc := NewService(store, nil)
	svc.SetPlanReader(&plansMock{plans: map[string]domain.Plan{
		"plan_old": {ID: "plan_old", Name: "Basic", BaseAmountCents: 1000, Currency: "USD", BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInAdvance},
		"plan_new": {ID: "plan_new", Name: "Pro", BaseAmountCents: 3000, Currency: "USD", BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInAdvance},
	}})
	return &planChangeRig{store: store, srv: NewHandler(svc).Routes(), subID: subID}
}

// serve sends one request to the router at proNow and decodes a JSON object
// answer; a non-object answer decodes to nil.
func (r *planChangeRig) serve(t *testing.T, method, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = req.WithContext(clock.WithEffectiveNow(auth.WithTenantID(context.Background(), "t1"), proNow))
	rr := httptest.NewRecorder()
	r.srv.ServeHTTP(rr, req)
	var answer map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &answer)
	return rr.Code, answer
}

// TestRoutes_PlanChangeRoutesServe_ItemRoutesGone: the router serves the
// plan change on the subscription, POST schedule-plan-change and DELETE
// scheduled-plan-change, and the item routes earlier releases served answer
// 404, so a caller still on them learns the route is gone instead of
// changing nothing.
func TestRoutes_PlanChangeRoutesServe_ItemRoutesGone(t *testing.T) {
	r := newPlanChangeRig(t)
	base := "/" + r.subID

	code, sub := r.serve(t, http.MethodPost, base+"/schedule-plan-change", `{"plan_id":"plan_new"}`)
	if code != http.StatusOK || sub["pending_plan_id"] != "plan_new" {
		t.Fatalf("schedule-plan-change: %d, pending_plan_id %v; want 200, plan_new", code, sub["pending_plan_id"])
	}
	code, sub = r.serve(t, http.MethodDelete, base+"/scheduled-plan-change", "")
	if _, pending := sub["pending_plan_id"]; code != http.StatusOK || pending {
		t.Fatalf("scheduled-plan-change: %d, pending_plan_id %v; want 200, none", code, sub["pending_plan_id"])
	}

	for _, c := range []struct{ method, path string }{
		{http.MethodPatch, base + "/items/si_1"},
		{http.MethodDelete, base + "/items/si_1/pending-change"},
	} {
		if code, _ := r.serve(t, c.method, c.path, `{"new_plan_id":"plan_new"}`); code != http.StatusNotFound {
			t.Errorf("%s %s: %d, want 404", c.method, c.path, code)
		}
	}
	if got, _ := r.store.Get(context.Background(), "t1", r.subID); got.PlanID != "plan_old" || got.PendingPlanID != "" {
		t.Errorf("after the item routes: plan %s, pending %q; want plan_old, nothing scheduled", got.PlanID, got.PendingPlanID)
	}
}

// TestGet_AnswerCarriesThePlanNotItems: the subscription answer names its
// plan and its scheduled change in plan_id, pending_plan_id and
// pending_plan_effective_at, the end of the period, and carries no items.
func TestGet_AnswerCarriesThePlanNotItems(t *testing.T) {
	r := newPlanChangeRig(t)
	if _, err := r.store.SetPendingPlanTx(context.Background(), nil, "t1", r.subID, "plan_new", proPeriodEnd); err != nil {
		t.Fatalf("schedule plan_new: %v", err)
	}

	code, sub := r.serve(t, http.MethodGet, "/"+r.subID, "")
	if code != http.StatusOK {
		t.Fatalf("get: %d, want 200", code)
	}
	if sub["plan_id"] != "plan_old" || sub["pending_plan_id"] != "plan_new" {
		t.Errorf("plan_id, pending_plan_id: %v, %v; want plan_old, plan_new", sub["plan_id"], sub["pending_plan_id"])
	}
	if want := proPeriodEnd.Format("2006-01-02T15:04:05Z07:00"); sub["pending_plan_effective_at"] != want {
		t.Errorf("pending_plan_effective_at: %v, want %s", sub["pending_plan_effective_at"], want)
	}
	if _, ok := sub["items"]; ok {
		t.Errorf("the answer carries items %v, want none", sub["items"])
	}
}
