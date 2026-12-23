package api

import (
	"net/http"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// A customer starts on a plan when created: the plan_id the create names, or
// the mode's default plan, or none when the mode has no default. The
// customer and their plan are one transaction, so a refused plan creates
// neither.
func TestCustomerCreate_StartsOnAPlan(t *testing.T) {
	r := newLagRigBare(t, 0) // plans A, B and C; customer lag_cust, created with no default plan
	at := lagP0.Add(14 * time.Hour)

	if got := r.customerField(r.custID, "plan_id"); got != nil {
		t.Fatalf("customer created with no default plan: plan_id %v, want null", got)
	}
	r.must(http.MethodPatch, "/v1/plans/"+r.planA, at, map[string]any{"default_for_new_customers": true}, http.StatusOK)

	// No plan_id: the default plan, as a subscription that starts at 00:00
	// that day, named after the plan, with its id as its code.
	c2 := r.must(http.MethodPost, "/v1/customers", at, map[string]any{"external_id": "c2", "display_name": "C2"}, http.StatusCreated)
	if c2["plan_id"] != r.planA {
		t.Fatalf("create with no plan_id: plan_id %v, want the default %s", c2["plan_id"], r.planA)
	}
	c2ID := c2["id"].(string)
	subs := r.must(http.MethodGet, "/v1/subscriptions?customer_id="+c2ID, at, nil, http.StatusOK)["data"].([]any)
	if len(subs) != 1 {
		t.Fatalf("c2 has %d subscriptions, want 1", len(subs))
	}
	sub := subs[0].(map[string]any)
	if sub["display_name"] != "plan_a" || sub["code"] != sub["id"] || sub["status"] != "active" ||
		sub["current_billing_period_start"] != lagP0.Format(time.RFC3339) || sub["current_billing_period_end"] != lagB.Format(time.RFC3339) {
		t.Errorf("c2's subscription = %v, want plan_a's name, its id as code, active over [%v, %v)", sub, lagP0, lagB)
	}
	if n := flowCount(t, r.db, `SELECT count(*) FROM webhook_outbox
		WHERE event_type = $1 AND payload->'subscription'->>'customer_id' = $2`, domain.EventSubscriptionCreated, c2ID); n != 1 {
		t.Errorf("subscription.created events for c2: %d, want 1", n)
	}
	if got := r.customerField(c2ID, "plan_id"); got != r.planA {
		t.Errorf("GET c2: plan_id %v, want %s", got, r.planA)
	}

	// A named plan wins over the default.
	c3 := r.must(http.MethodPost, "/v1/customers", at, map[string]any{"external_id": "c3", "display_name": "C3", "plan_id": r.planB}, http.StatusCreated)
	if c3["plan_id"] != r.planB {
		t.Errorf("create naming plan B: plan_id %v, want %s", c3["plan_id"], r.planB)
	}

	// A plan the mode does not have, or an archived one, creates nothing:
	// no customer, and no audit row for one.
	r.must(http.MethodPatch, "/v1/plans/"+r.planC, at, map[string]any{"status": "archived"}, http.StatusOK)
	testMode := r.must(http.MethodPost, "/v1/plans", at, map[string]any{"code": "test_mode", "name": "test_mode", "currency": "USD"}, http.StatusCreated)["id"].(string)
	r.exec(`UPDATE plans SET livemode = false WHERE id = $1`, testMode)
	const customerCreates = `SELECT count(*) FROM audit_log WHERE resource_type = 'customer' AND action = 'create'`
	audited := flowCount(t, r.db, customerCreates)
	for name, refused := range map[string]struct {
		planID string
		status int
	}{
		"unknown plan":         {"hc_pln_missing", http.StatusUnprocessableEntity},
		"plan of another mode": {testMode, http.StatusUnprocessableEntity},
		"archived plan":        {r.planC, http.StatusConflict},
	} {
		code, raw := r.do(http.MethodPost, "/v1/customers", at, map[string]any{"external_id": "refused", "display_name": "R", "plan_id": refused.planID})
		if code != refused.status {
			t.Errorf("%s: %d %s, want %d", name, code, raw, refused.status)
		}
		if n := r.must(http.MethodGet, "/v1/customers?external_id=refused", at, nil, http.StatusOK)["total"]; n != 0.0 {
			t.Errorf("%s: %v customers created, want 0", name, n)
		}
	}
	if n := flowCount(t, r.db, customerCreates); n != audited {
		t.Errorf("customer create audit rows after the refusals: %d, want %d", n, audited)
	}

	// ?plan=none lists the customers with no plan: lag_cust only.
	none := r.must(http.MethodGet, "/v1/customers?plan=none", at, nil, http.StatusOK)
	if data := none["data"].([]any); none["total"] != 1.0 || data[0].(map[string]any)["id"] != r.custID {
		t.Errorf("?plan=none = %v, want lag_cust alone", none)
	}
}

// The default role moves with one write: giving it to a plan takes it from
// the plan that had it, and each plan gets an audit line. An archived plan
// can neither hold it nor take it. A plan made from a price list can take it too.
func TestDefaultPlan_RoleMoves(t *testing.T) {
	r := newLagRigBare(t, 0)
	at := lagP0.Add(time.Hour)
	setDefault := func(planID string, on bool, want int) map[string]any {
		return r.must(http.MethodPatch, "/v1/plans/"+planID, at, map[string]any{"default_for_new_customers": on}, want)
	}

	setDefault(r.planA, true, http.StatusOK)
	if b := setDefault(r.planB, true, http.StatusOK); b["default_for_new_customers"] != true {
		t.Fatalf("PATCH B: default_for_new_customers %v, want true", b["default_for_new_customers"])
	}
	if a := r.must(http.MethodGet, "/v1/plans/"+r.planA, at, nil, http.StatusOK); a["default_for_new_customers"] != false {
		t.Errorf("A after B took the role: default_for_new_customers %v, want false", a["default_for_new_customers"])
	}
	if n := flowCount(t, r.db, `SELECT count(*) FROM audit_log WHERE resource_type = 'plan' AND resource_id = $1
		AND metadata->>'default_for_new_customers' = 'false' AND metadata->>'default_moved_to' = $2`, r.planA, r.planB); n != 1 {
		t.Errorf("audit lines saying A lost the role to B: %d, want 1", n)
	}

	r.must(http.MethodPatch, "/v1/plans/"+r.planB, at, map[string]any{"status": "archived"}, http.StatusConflict)
	r.must(http.MethodPatch, "/v1/plans/"+r.planC, at, map[string]any{"status": "archived"}, http.StatusOK)
	setDefault(r.planC, true, http.StatusConflict)

	made := r.must(http.MethodPost, "/v1/price-lists/ai_models/plans", at, map[string]any{"name": "AI API", "code": "ai_api_pro", "default_for_new_customers": true}, http.StatusCreated)
	listPlan := made["id"].(string)
	if p := r.must(http.MethodGet, "/v1/plans/"+listPlan, at, nil, http.StatusOK); made["default_for_new_customers"] != true || p["default_for_new_customers"] != true {
		t.Errorf("list plan made with the flag: default_for_new_customers %v, want true", p["default_for_new_customers"])
	}
	if b := r.must(http.MethodGet, "/v1/plans/"+r.planB, at, nil, http.StatusOK); b["default_for_new_customers"] != false {
		t.Errorf("B after the list plan took the role: default_for_new_customers %v, want false", b["default_for_new_customers"])
	}
	if n := flowCount(t, r.db, `SELECT count(*) FROM audit_log WHERE resource_type = 'plan' AND resource_id = $1
		AND metadata->>'default_moved_to' = $2`, r.planB, listPlan); n != 1 {
		t.Errorf("audit lines saying B lost the role to the list plan: %d, want 1", n)
	}

	// false leaves the mode with no default: a new customer starts with none.
	setDefault(listPlan, false, http.StatusOK)
	if c := r.must(http.MethodPost, "/v1/customers", at, map[string]any{"external_id": "c2", "display_name": "C2"}, http.StatusCreated); c["plan_id"] != nil {
		t.Errorf("create with no default plan: plan_id %v, want null", c["plan_id"])
	}
}
