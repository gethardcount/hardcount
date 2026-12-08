package api

import (
	"net/http"
	"testing"
	"time"
)

// TestE2E_PlanChange_LateUsageIsNotBilled: an event stamped a few seconds
// before a move, an end or an archive, that reaches Hardcount after it, is
// stored and billed on no invoice. The ended record's final invoice was
// written at the change, and a new record's window for the meter starts
// where the old one ended. The event's answer names why: not_on_plan when
// the new plan does not price the meter, else outside_subscription. Only a
// one-off invoice can bill it.
//
// Mutation-verify: make usageFloors.start ignore other subscriptions'
// coverage ends → the move to a plan on the meter answers the late event
// with no billing_status.
func TestE2E_PlanChange_LateUsageIsNotBilled(t *testing.T) {
	changeAt := dayAt(14, 0)
	for _, tc := range []struct {
		name, want string
		change     func(r *lagRig)
	}{
		{"move to a plan on the meter", "outside_subscription", func(r *lagRig) {
			r.must(http.MethodPost, "/v1/customers/"+r.custID+"/plan", changeAt, map[string]any{"plan_id": r.planB}, http.StatusOK)
		}},
		{"move to a plan off the meter", "not_on_plan", func(r *lagRig) {
			other := r.must(http.MethodPost, "/v1/meters", lagP0, map[string]any{
				"event_name": "other_calls", "name": "Other calls", "unit": "calls",
			}, http.StatusCreated)["id"].(string)
			off := r.must(http.MethodPost, "/v1/plans", lagP0, map[string]any{
				"code": "plan_off", "name": "Off the meter", "currency": "USD", "prices": centPrices([]string{other}),
			}, http.StatusCreated)["id"].(string)
			r.must(http.MethodPost, "/v1/customers/"+r.custID+"/plan", changeAt, map[string]any{"plan_id": off}, http.StatusOK)
		}},
		{"end", "outside_subscription", func(r *lagRig) {
			r.must(http.MethodDelete, "/v1/customers/"+r.custID+"/plan", changeAt, nil, http.StatusOK)
		}},
		{"archive", "outside_subscription", func(r *lagRig) {
			r.must(http.MethodPatch, "/v1/customers/"+r.custID, changeAt, map[string]any{"status": "archived"}, http.StatusOK)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLagRigBare(t, 100_000)
			r.must(http.MethodPost, "/v1/customers/"+r.custID+"/plan", lagP0, map[string]any{"plan_id": r.planA}, http.StatusOK)
			old := r.activeSubID()
			r.ingestAt(dayAt(9, 0), dayAt(9, 1), 10)

			tc.change(r)
			late := r.must(http.MethodPost, "/v1/usage-events", changeAt.Add(5*time.Second), map[string]any{
				"external_customer_id": r.custExt, "event_name": "calls", "quantity": 7,
				"timestamp": changeAt.Add(-5 * time.Second).Format(time.RFC3339), "idempotency_key": "late-after-change",
			}, http.StatusCreated)
			if late["billing_status"] != tc.want {
				t.Fatalf("billing_status %v, want %s", late["billing_status"], tc.want)
			}

			// The final invoice bills the 10 calls before the change, and the
			// April close bills nothing more: the 7 late calls are on no
			// invoice.
			if got := r.finalInvoice(old).sum("usage"); got != 10 {
				t.Fatalf("final invoice usage %d cents, want 10", got)
			}
			r.run(lagB.Add(2 * time.Hour))
			billed := usageBilled(r.invoicesOf(old))
			if now := r.activeSubID(); now != "" {
				billed += usageBilled(r.invoicesOf(now))
			}
			if billed != 10 {
				t.Fatalf("usage billed %d cents in all, want 10", billed)
			}
			wantUsageBilledOnce(t)
		})
	}
}
