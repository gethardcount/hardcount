package api

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestE2E_CustomerArchive_NamesTheSubscriptionsThatStillBill: archiving is
// refused while the customer's active subscription bills, and the answer
// names it. A canceled one does not count.
func TestE2E_CustomerArchive_NamesTheSubscriptionsThatStillBill(t *testing.T) {
	r := newPPRig(t, "customer archive")
	cust := r.customer("ca-cus")
	create := func(code, name string) string {
		plan, _ := r.plan(code)
		return flowStr(r.must(time.Time{}, http.MethodPost, "/v1/subscriptions", map[string]any{
			"code": code, "display_name": name, "customer_id": cust, "plan_id": plan,
		}, http.StatusCreated), "id")
	}
	cancel := func(id string) {
		r.must(time.Time{}, http.MethodPost, "/v1/subscriptions/"+id+"/cancel", map[string]any{}, http.StatusOK)
	}
	cancel(create("a", "First"))
	second := create("b", "Second")
	msg := r.refused(http.MethodPatch, "/v1/customers/"+cust, map[string]any{"status": "archived"}, http.StatusConflict, "invalid_state")
	if want := "1 subscription that still bills (Second)"; !strings.Contains(msg, want) {
		t.Errorf("refusal %q, want it to say %q", msg, want)
	}
	cancel(second)
	r.must(time.Time{}, http.MethodPatch, "/v1/customers/"+cust, map[string]any{"status": "archived"}, http.StatusOK)
}
