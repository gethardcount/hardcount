package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/testutil"
)

// A plan change is refused when the new plan's billing timing is edited after
// the change read it. Accepted, the subscription's next close fails on every
// run: the invoice for its usage has the period of the base fee's invoice.
//
// The edit's transaction holds the plan as pricing's UpdatePlan does, and
// commits while the change's write waits for the plan.
func TestE2E_SchedulePlanChange_RefusedWhenTheTimingIsEditedBesideIt(t *testing.T) {
	r := newPPRig(t, "timing race")
	ctx := context.Background()
	admin := testutil.AdminPool(t)
	calls := r.meter("calls", "sum")
	from, prices := r.shapePlan("from", "monthly", 1000, "in_advance", perUnit(calls, "10", nil))
	to, _ := r.shapePlan("to", "monthly", 2000, "in_advance")
	sub, p0, p1 := r.subscribe(time.Time{}, r.customer("tr-cus"), from)
	r.ingest(time.Time{}, "tr-cus", "calls", 10, recent(p0), nil)

	edit := hold(t, admin, `SELECT 1 FROM plans WHERE id = $1 FOR UPDATE`, to)
	if _, err := edit.tx.Exec(`UPDATE plans SET base_bill_timing = 'in_arrears' WHERE id = $1`, to); err != nil {
		t.Fatal(err)
	}
	schedule := r.async(http.MethodPost, "/v1/subscriptions/"+sub+"/schedule-plan-change", map[string]any{"plan_id": to})
	testutil.WaitForLockWaiter(t, ctx, admin, "SET pending_plan_id = $1")
	if err := edit.tx.Commit(); err != nil {
		t.Fatal(err)
	}
	got := wait(t, "schedule", schedule)
	if got.code != http.StatusUnprocessableEntity || flowStr(got.body, "error", "param") != "plan_id" {
		t.Errorf("schedule: %d %s, want 422 on plan_id", got.code, got.raw)
	}

	// The close bills the usage and the next period's base fee, on the plan the
	// subscription has.
	r.run(p1.Add(time.Hour))
	wantLines(t, "the close", r.cycle(sub, p1), names(prices[0], "calls"), `
base_fee "from - base fee" amount=1000
usage "calls (units)" qty=10 amount=100 price=calls`)
}
