package subscription

import (
	"bytes"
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

func (c *capturingAudit) actions() []string {
	out := make([]string, 0, len(c.entries))
	for _, e := range c.entries {
		out = append(out, e.action)
	}
	return out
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
	sub, err := store.CreateWithBill(context.Background(), tenantID, domain.Subscription{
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

// TestHandler_ScheduleCancel_SetsTheSchedule covers the soft-cancel handler
// surface: a request with no body is accepted, the row picks up
// CancelAtPeriodEnd=true, and status remains active (schedule must not flip
// status). Audit logging is wired in handler.go and exercised in the
// integration tests; here we focus on the contract a UI client depends on.
// subscription.cancel_scheduled is queued in the schedule's transaction
// (TestLifecycleEvents_ContextEndsAfterCommit_EventIsQueued).
func TestHandler_ScheduleCancel_SetsTheSchedule(t *testing.T) {
	ctx := context.Background()
	tenantID := "t1"
	store := newMemStore()
	subID := seedSub(t, store, tenantID, "cus_1", "plan_old")
	svc := NewService(store, nil)
	h := NewHandler(svc)

	req := httptest.NewRequest(http.MethodPost, "/subscriptions/"+subID+"/schedule-cancel", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", subID)
	req = req.WithContext(auth.WithTenantID(
		context.WithValue(ctx, chi.RouteCtxKey, rctx),
		tenantID,
	))

	rr := httptest.NewRecorder()
	h.scheduleCancel(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200. body=%s", rr.Code, rr.Body.String())
	}

	var got domain.Subscription
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !got.CancelAtPeriodEnd {
		t.Error("response must reflect cancel_at_period_end=true")
	}
	if got.Status != domain.SubscriptionActive {
		t.Errorf("status: got %q, want active (schedule must not flip status)", got.Status)
	}
}

// TestHandler_ScheduleCancel_RefusesABody: schedule-cancel takes no body, so
// a body that names a cancel date or the at-period-end choice is a 422 naming
// that field, and nothing is scheduled.
func TestHandler_ScheduleCancel_RefusesABody(t *testing.T) {
	ctx := context.Background()
	tenantID := "t1"
	store := newMemStore()
	subID := seedSub(t, store, tenantID, "cus_1", "plan_old")
	h := NewHandler(NewService(store, nil))

	for _, tc := range []struct{ body, param string }{
		{`{"cancel_at": "2099-01-01T00:00:00Z"}`, "cancel_at"},
		{`{"at_period_end": true}`, "at_period_end"},
	} {
		t.Run(tc.body, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/subscriptions/"+subID+"/schedule-cancel", bytes.NewBufferString(tc.body))
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("id", subID)
			req = req.WithContext(auth.WithTenantID(
				context.WithValue(ctx, chi.RouteCtxKey, rctx),
				tenantID,
			))
			rr := httptest.NewRecorder()
			h.scheduleCancel(rr, req)
			if rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status: got %d, want 422. body=%s", rr.Code, rr.Body.String())
			}
			var env struct {
				Error struct {
					Param string `json:"param"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if env.Error.Param != tc.param {
				t.Errorf("param: got %q, want %q", env.Error.Param, tc.param)
			}
			if store.subs[subID].CancelAtPeriodEnd {
				t.Error("a refused request scheduled the cancel")
			}
		})
	}
}

// TestHandler_ClearScheduledCancel_ClearsTheSchedule covers the inverse: a
// sub with a scheduled cancel can have it cleared via DELETE.
// subscription.cancel_cleared is queued in the clear's transaction
// (TestLifecycleEvents_ContextEndsAfterCommit_EventIsQueued).
func TestHandler_ClearScheduledCancel_ClearsTheSchedule(t *testing.T) {
	ctx := context.Background()
	tenantID := "t1"
	store := newMemStore()
	subID := seedSub(t, store, tenantID, "cus_1", "plan_old")
	svc := NewService(store, nil)
	if _, err := svc.ScheduleCancel(ctx, tenantID, subID); err != nil {
		t.Fatalf("seed schedule: %v", err)
	}
	h := NewHandler(svc)

	req := httptest.NewRequest(http.MethodDelete, "/subscriptions/"+subID+"/scheduled-cancel", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", subID)
	req = req.WithContext(auth.WithTenantID(
		context.WithValue(ctx, chi.RouteCtxKey, rctx),
		tenantID,
	))
	rr := httptest.NewRecorder()
	h.clearScheduledCancel(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200. body=%s", rr.Code, rr.Body.String())
	}

	var got domain.Subscription
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.CancelAtPeriodEnd {
		t.Error("cancel_at_period_end should be cleared")
	}
}

// TestHandler_ClearScheduledCancel_NoneScheduled_WritesNoAudit: clearing a
// cancel that is not scheduled answers 200 with the subscription and changes
// nothing. So it writes no audit entry. The store writes nothing either, so
// it queues no subscription.cancel_cleared
// (TestLifecycleEvents_ContextEndsAfterCommit_EventIsQueued).
func TestHandler_ClearScheduledCancel_NoneScheduled_WritesNoAudit(t *testing.T) {
	ctx := context.Background()
	tenantID := "t1"
	store := newMemStore()
	subID := seedSub(t, store, tenantID, "cus_1", "plan_old")
	before, err := store.Get(ctx, tenantID, subID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	audits := &capturingAudit{}
	h := NewHandler(NewService(store, nil))
	h.SetAuditLogger(audits)

	req := httptest.NewRequest(http.MethodDelete, "/subscriptions/"+subID+"/scheduled-cancel", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", subID)
	req = req.WithContext(auth.WithTenantID(
		context.WithValue(ctx, chi.RouteCtxKey, rctx),
		tenantID,
	))
	rr := httptest.NewRecorder()
	h.clearScheduledCancel(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200. body=%s", rr.Code, rr.Body.String())
	}
	var got struct {
		ID        string    `json:"id"`
		UpdatedAt time.Time `json:"updated_at"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.ID != subID || !got.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("response: id %s updated_at %v, want %s unchanged at %v", got.ID, got.UpdatedAt, subID, before.UpdatedAt)
	}
	if len(audits.entries) != 0 {
		t.Errorf("audit entries %v, want none", audits.actions())
	}
}

// eventSubscription checks a subscription event against the payload rule
// (ADR-131) and returns the subscription it carries. The subscription holds
// one plan, so neither the event nor the subscription names an item.
func eventSubscription(t *testing.T, eventType string, data map[string]any) map[string]any {
	t.Helper()
	if err := domain.CheckWebhookData(eventType, data); err != nil {
		t.Fatal(err)
	}
	if _, ok := data["item_id"]; ok {
		t.Errorf("%s carries item_id %v, want none", eventType, data["item_id"])
	}
	sub := data[domain.WebhookResourceSubscription].(map[string]any)
	if _, ok := sub["items"]; ok {
		t.Errorf("%s's subscription carries items %v, want none", eventType, sub["items"])
	}
	return sub
}
