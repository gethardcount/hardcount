package pricing

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

// TestGetPlan_Used: GET /v1/plans/{id} carries whether the plan is used,
// so the plan page can disable what the server would refuse. False is sent,
// not omitted. A plan no price list made has no price_list.
func TestGetPlan_Used(t *testing.T) {
	for _, used := range []bool{false, true} {
		store := newMemStore()
		svc := NewService(store)
		p, _, err := svc.CreatePlan(context.Background(), "tnt_test", CreatePlanInput{
			Code: "pro", Name: "Pro", Currency: "USD",
		})
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
		store.used[p.ID] = used
		rr := doJSON(t, NewHandler(svc).getPlan, http.MethodGet, "/", "", map[string]string{"id": p.ID})
		if rr.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if got, ok := body["used"].(bool); !ok || got != used {
			t.Errorf("used = %v (present %v), want %v", body["used"], ok, used)
		}
		if _, has := body["price_list"]; has {
			t.Errorf("price_list = %v on a plan no list made, want it absent", body["price_list"])
		}
		if body["code"] != "pro" {
			t.Errorf("plan fields must stay at the top level: %v", body)
		}
	}
}
