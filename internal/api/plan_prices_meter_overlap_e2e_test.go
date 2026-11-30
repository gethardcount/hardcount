package api

import (
	"net/http"
	"testing"
	"time"
)

// A price for a meter that is new to a plan is refused while a customer with a
// subscription on the plan has another that would bill the same usage:
//
//   - one on a plan that has the meter, or scheduled to move to it;
//   - one on the same plan, or scheduled to move to it, as an earlier release
//     could leave.
//
// It is accepted when the customer's other subscription has neither.
func TestE2E_PlanPrices_NewMeter_RefusedWhenAnotherSubscriptionBillsIt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  string // an UPDATE of the other subscription, given the plan and its id
		onMeter bool   // the other subscription's plan has the meter
		want    int
	}{
		{name: "the other's plan has the meter", onMeter: true, want: http.StatusConflict},
		{name: "the other moves to a plan with the meter", change: `UPDATE subscriptions SET pending_plan_id = plan_id, pending_plan_effective_at = current_billing_period_end, plan_id = (SELECT id FROM plans WHERE code = 'empty') WHERE $1 <> '' AND id = $2`, onMeter: true, want: http.StatusConflict},
		{name: "the other is on the same plan", change: `UPDATE subscriptions SET plan_id = $1 WHERE id = $2`, want: http.StatusConflict},
		{name: "both move to the same plan", change: `UPDATE subscriptions SET pending_plan_id = $1, pending_plan_effective_at = current_billing_period_end, plan_id = (SELECT id FROM plans WHERE code = 'empty') WHERE customer_id = (SELECT customer_id FROM subscriptions WHERE id = $2)`, want: http.StatusConflict},
		{name: "the other has neither", want: http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newPPRig(t, "new meter overlap")
			calls := r.meter("calls", "sum")
			plan, _ := r.plan("pro")
			r.plan("empty")
			var prices []map[string]any
			if tc.onMeter {
				prices = append(prices, perUnit(calls, "5", nil))
			}
			otherPlan, _ := r.plan("other", prices...)
			cust := r.customer("pp-overlap")
			r.subscribe(time.Time{}, cust, plan)
			other, _, _ := r.subscribe(time.Time{}, cust, otherPlan)
			if tc.change != "" {
				r.exec(tc.change, plan, other)
			}

			before := r.count(`SELECT count(*) FROM plan_prices WHERE plan_id = $1`, plan)
			code, out, raw := r.do(time.Time{}, http.MethodPost, "/v1/plans/"+plan+"/prices", map[string]any{
				"meter_id": calls, "mode": "per_unit", "unit_amount_cents": "10",
			})
			if code != tc.want || (tc.want == http.StatusConflict && flowStr(out, "error", "code") != "meter_overlap") {
				t.Errorf("price write: %d %s, want %d", code, raw, tc.want)
			}
			wrote := r.count(`SELECT count(*) FROM plan_prices WHERE plan_id = $1`, plan) - before
			if want := map[bool]int{true: 1, false: 0}[tc.want == http.StatusCreated]; wrote != want {
				t.Errorf("%d prices written, want %d", wrote, want)
			}
		})
	}
}
