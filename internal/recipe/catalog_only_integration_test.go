package recipe

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestService_Instantiate_TouchesOnlyTheCatalog: an install creates meters,
// a plan and its prices, and nothing else (ADR-130 §15, approved 2026-10-23):
// no webhook endpoint. The install record and its audit row name only
// catalog objects.
func TestService_Instantiate_TouchesOnlyTheCatalog(t *testing.T) {
	f := newRecipeFixture(t)
	tenantID := testutil.CreateTestTenant(t, f.db, "catalog only")
	ctx := postgres.WithLivemode(context.Background(), false)

	for _, key := range []string{"anthropic_style", "openai_style"} {
		inst, err := f.svc.Instantiate(ctx, tenantID, key, nil, InstantiateOptions{})
		if err != nil {
			t.Fatalf("Instantiate %s: %v", key, err)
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
				t.Errorf("%s: created_objects has %q", key, k)
			}
		}
	}

	if n := countRows(t, f.db, tenantID, "webhook_endpoints"); n != 0 {
		t.Errorf("webhook_endpoints: %d, want 0", n)
	}
	if n := countRows(t, f.db, tenantID, "plans"); n != 2 {
		t.Errorf("plans: %d, want 2", n)
	}
}
