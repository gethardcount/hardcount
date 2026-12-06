package subscription

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/auth"
)

// TestMutationRoutes_UnknownFieldRefused: the subscription mutation routes
// dropped an unknown key silently, so a typo changed money. Each route now
// refuses the key with a 422 naming it, before the service runs (the handler
// has no subscription to act on).
func TestMutationRoutes_UnknownFieldRefused(t *testing.T) {
	h := NewHandler(NewService(newMemStore(), nil))
	srv := h.Routes()

	cases := []struct {
		method, path, body, param string
	}{
		{http.MethodPost, "/sub_1/schedule-cancel", `{"cancel_at_period_end":true}`, "cancel_at_period_end"},
	}
	runUnknownFieldCases(t, srv, cases)
}

// TestCreate_ItemsRefused: a subscription holds one plan, named by plan_id.
// A create body with items, the shape earlier releases took, is refused
// with a 422 naming items, as any unknown field is, whatever it holds, and
// no subscription is made.
func TestCreate_ItemsRefused(t *testing.T) {
	store := newMemStore()
	h := NewHandler(NewService(store, nil))
	runUnknownFieldCases(t, h.Routes(), []struct{ method, path, body, param string }{
		{http.MethodPost, "/", `{"code":"seq","display_name":"Seq","customer_id":"cus_1","items":[{"plan_id":"plan_1"}]}`, "items"},
		{http.MethodPost, "/", `{"code":"seq","display_name":"Seq","customer_id":"cus_1","plan_id":"plan_1","items":[]}`, "items"},
	})
	if n := len(store.subs); n != 0 {
		t.Errorf("%d subscriptions saved, want none", n)
	}
}

func runUnknownFieldCases(t *testing.T, srv http.Handler, cases []struct{ method, path, body, param string }) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.method+" "+c.path+" "+c.body, func(t *testing.T) {
			req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
			req = req.WithContext(auth.WithTenantID(req.Context(), "t1"))
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, req)
			if rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status %d, want 422; body %s", rr.Code, rr.Body.String())
			}
			var env struct {
				Error struct {
					Param string `json:"param"`
				} `json:"error"`
			}
			_ = json.Unmarshal(rr.Body.Bytes(), &env)
			if env.Error.Param != c.param {
				t.Errorf("param: got %q, want %q", env.Error.Param, c.param)
			}
		})
	}
}
