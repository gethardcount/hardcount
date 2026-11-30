package api

import (
	"net/http"
	"testing"
	"time"
)

// A customer has two active subscriptions on one plan, as a release that
// allowed it left them. A price for a meter the plan does not have is refused:
// both subscriptions would bill the meter's usage.
func TestE2E_PlanPrices_NewMeterOnAPlanACustomerHasTwice_Refused(t *testing.T) {
	r := newPPRig(t, "same plan pair")
	calls := r.meter("calls", "sum")
	plan, _ := r.plan("pro")
	cust := r.customer("pp-pair")
	_, _, _ = r.subscribe(time.Time{}, cust, plan)
	otherPlan, _ := r.plan("other")
	second, _, _ := r.subscribe(time.Time{}, cust, otherPlan)
	// No write puts the second one on the plan now.
	r.exec(`UPDATE subscriptions SET plan_id = $1 WHERE id = $2`, plan, second)
	r.exec(`UPDATE billing_intervals SET plan_id = $1 WHERE subscription_id = $2`, plan, second)

	r.refused(http.MethodPost, "/v1/plans/"+plan+"/prices", map[string]any{
		"meter_id": calls, "mode": "per_unit", "unit_amount_cents": "10",
	}, http.StatusConflict, "meter_overlap")
	if n := r.count(`SELECT count(*) FROM plan_prices WHERE plan_id = $1`, plan); n != 0 {
		t.Errorf("%d prices written, want 0", n)
	}
}
