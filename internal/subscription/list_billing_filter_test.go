package subscription

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// TestListHandler_BillingParam: ?billing= is a closed set. An unknown value is
// a 422, never an unfiltered list.
func TestListHandler_BillingParam(t *testing.T) {
	const tenantID = "t1"
	store := newMemStore()
	seedSub(t, store, tenantID, "cus_1", "plan_old")
	h := testparts.Fill(NewHandler(NewService(store, nil)))

	for query, want := range map[string]int{
		"":                  http.StatusOK,
		"?billing=failing":  http.StatusOK,
		"?billing=parked":   http.StatusUnprocessableEntity,
		"?billing=FAILING":  http.StatusUnprocessableEntity,
		"?billing=failing+": http.StatusUnprocessableEntity,
	} {
		req := httptest.NewRequest(http.MethodGet, "/subscriptions"+query, nil)
		req = req.WithContext(auth.WithTenantID(req.Context(), tenantID))
		rr := httptest.NewRecorder()
		h.list(rr, req)
		if rr.Code != want {
			t.Errorf("GET /subscriptions%s: got %d, want %d (%s)", query, rr.Code, want, rr.Body.String())
		}
	}
}
