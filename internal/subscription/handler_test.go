package subscription

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// A fixed reference window: a full 30-day calendar month (June 2026) with
// "now" at the midpoint, so day counts are exact regardless of the wall
// clock. Pair these with a ctx bound via clock.WithEffectiveNow(proNow).
var (
	proPeriodStart = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	proPeriodEnd   = time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)  // exact 30-day month
	proNow         = time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC) // 15 of 30 days remain
)

// seedSub creates an active subscription on `initialPlan` with a 30-day
// period centered on now, and returns its id. For a test that needs fixed
// instants, use seedSubAt with the pro* window above.
func seedSub(t *testing.T, store *memStore, tenantID, custID, initialPlan string) string {
	t.Helper()
	now := time.Now().UTC()
	return seedSubAt(t, store, tenantID, custID, initialPlan, now.Add(-15*24*time.Hour), now.Add(15*24*time.Hour))
}

// seedSubAt is seedSub with an explicit billing period. Pair with a ctx
// bound to a fixed instant inside [periodStart, periodEnd] via
// clock.WithEffectiveNow.
func seedSubAt(t *testing.T, store *memStore, tenantID, custID, initialPlan string, periodStart, periodEnd time.Time) string {
	t.Helper()
	sub, err := store.create(context.Background(), tenantID, domain.Subscription{
		Code:        fmt.Sprintf("sub-%d", len(store.subs)+1),
		DisplayName: "Test Sub", CustomerID: custID,
		Status:                    domain.SubscriptionActive,
		CurrentBillingPeriodStart: &periodStart,
		CurrentBillingPeriodEnd:   &periodEnd,
		PlanID:                    initialPlan,
	})
	if err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	return sub.ID
}
