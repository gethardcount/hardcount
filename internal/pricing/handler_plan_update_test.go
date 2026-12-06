package pricing

import (
	"context"
	"net/http"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
)

// TestUpdatePlan_OmittedDescriptionIsKept: PATCH /v1/plans/{id} leaves
// the description alone when the body omits it. The dashboard's edit dialog
// never sends it, so a write-on-omit cleared one set through the API.
// Sending the key still writes it, and an empty string still clears it.
func TestUpdatePlan_OmittedDescriptionIsKept(t *testing.T) {
	const desc = "For growing teams"

	seed := func(t *testing.T) (*Service, domain.Plan) {
		t.Helper()
		svc := NewService(newMemStore())
		p, _, err := svc.CreatePlan(context.Background(), "tnt_test", CreatePlanInput{
			Code: "pro", Name: "Pro", Currency: "USD", Description: desc,
		})
		if err != nil {
			t.Fatalf("seed plan: %v", err)
		}
		return svc, p
	}

	cases := []struct {
		name     string
		body     string
		wantDesc string
	}{
		{"rename only", `{"name":"Pro 2"}`, desc},
		{"archive only", `{"status":"archived"}`, desc},
		{"empty body", `{}`, desc},
		{"explicit null keeps", `{"description":null}`, desc},
		{"set", `{"description":"New text"}`, "New text"},
		{"empty string clears", `{"description":""}`, ""},
		{"whitespace is trimmed", `{"description":"  Spaced  "}`, "Spaced"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, p := seed(t)
			rr := doJSON(t, NewHandler(svc).updatePlan, http.MethodPatch, "/", tc.body, map[string]string{"id": p.ID})
			if rr.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
			}
			got, err := svc.GetPlan(context.Background(), "tnt_test", p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Description != tc.wantDesc {
				t.Errorf("description = %q, want %q", got.Description, tc.wantDesc)
			}
		})
	}
}
