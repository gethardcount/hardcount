package recipe

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestService_Instantiate_TouchesOnlyTheCatalog: an install creates meters,
// a plan and its prices, and no webhook endpoint (ADR-130 §15, approved
// 2026-10-23). Beside them it saves provider costs, which bill no one. The
// install record names only catalog objects.
func TestService_Instantiate_TouchesOnlyTheCatalog(t *testing.T) {
	f := newRecipeFixture(t)
	tenantID := testutil.CreateTestTenant(t, f.db, "catalog only")
	ctx := postgres.WithLivemode(context.Background(), false)

	inst, err := f.svc.Instantiate(ctx, tenantID, "ai_models", nil, InstantiateOptions{})
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	b, err := json.Marshal(inst.CreatedObjects)
	if err != nil {
		t.Fatal(err)
	}
	var objs map[string]any
	if err := json.Unmarshal(b, &objs); err != nil {
		t.Fatal(err)
	}
	for k := range objs {
		if k != "meter_ids" && k != "plan_ids" && k != "price_ids" {
			t.Errorf("created_objects has %q", k)
		}
	}

	if n := countRows(t, f.db, tenantID, "webhook_endpoints"); n != 0 {
		t.Errorf("webhook_endpoints: %d, want 0", n)
	}
	if n := countRows(t, f.db, tenantID, "plans"); n != 1 {
		t.Errorf("plans: %d, want 1", n)
	}
}
