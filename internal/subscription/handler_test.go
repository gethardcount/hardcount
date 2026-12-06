package subscription

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
)

// ---------------------------------------------------------------------------
// Mocks for handler-level tests.
// ---------------------------------------------------------------------------

// capturingAudit records audit Log calls so a test can assert what a handler
// wrote, without a real DB. Satisfies auditRecorder. It keeps no instant: the
// real writer stores created_at from the wall clock, not from ctx.
type capturingAudit struct {
	entries []capturedAudit
}

type capturedAudit struct {
	action string
	meta   map[string]any
}

func (c *capturingAudit) Log(_ context.Context, _, action, _, _, _ string, metadata map[string]any) error {
	c.entries = append(c.entries, capturedAudit{action: action, meta: metadata})
	return nil
}

func (c *capturingAudit) Query(_ context.Context, _ string, _ audit.QueryFilter) ([]domain.AuditEntry, int, error) {
	return nil, 0, nil
}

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
	sub, err := store.CreateWithCheck(context.Background(), tenantID, domain.Subscription{
		Code:        fmt.Sprintf("sub-%d", len(store.subs)+1),
		DisplayName: "Test Sub", CustomerID: custID,
		Status:                    domain.SubscriptionActive,
		BillingTime:               domain.BillingTimeCalendar,
		CurrentBillingPeriodStart: &periodStart,
		CurrentBillingPeriodEnd:   &periodEnd,
		PlanID:                    initialPlan,
	}, nil)
	if err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	return sub.ID
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Handler tests for each mutating subscription route. Every subscription
// event is queued in the transaction of its change by the store's writers.
// The real-Postgres tests (outbox_in_tx_integration_test.go,
// lifecycle_outbox_integration_test.go) check that each event commits with
// its change.
// ---------------------------------------------------------------------------

func TestHandler_Cancel_CancelsTheSubscription(t *testing.T) {
	ctx := context.Background()
	tenantID := "t1"
	store := newMemStore()
	subID := seedSub(t, store, tenantID, "cus_1", "plan_old")
	svc := NewService(store, nil)
	h := NewHandler(svc)

	req := httptest.NewRequest(http.MethodPost, "/subscriptions/"+subID+"/cancel", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", subID)
	req = req.WithContext(auth.WithTenantID(
		context.WithValue(ctx, chi.RouteCtxKey, rctx),
		tenantID,
	))

	rr := httptest.NewRecorder()
	h.cancel(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200. body=%s", rr.Code, rr.Body.String())
	}
	var got domain.Subscription
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Status != domain.SubscriptionCanceled {
		t.Errorf("status: got %q, want canceled", got.Status)
	}
	// subscription.canceled is queued in the cancel tx by the store's cancel
	// writer, proven by lifecycle_outbox_integration_test.go.
}
