package subscription

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
)

// ---------------------------------------------------------------------------
// Mocks for handler-level tests.
// ---------------------------------------------------------------------------

type plansMock struct{ plans map[string]domain.Plan }

func (m *plansMock) GetPlan(_ context.Context, _, id string) (domain.Plan, error) {
	p, ok := m.plans[id]
	if !ok {
		return domain.Plan{}, errors.New("plan not found")
	}
	return p, nil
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

// planChangeRequest builds a request for the schedule-plan-change handler
// (POST, with body) or the scheduled-plan-change one (DELETE, body nil),
// with the chi context's {id} param so chi.URLParam resolves it.
func planChangeRequest(ctx context.Context, method, subID string, body []byte) *http.Request {
	path := "/subscriptions/" + subID + "/schedule-plan-change"
	if method == http.MethodDelete {
		path = "/subscriptions/" + subID + "/scheduled-plan-change"
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", subID)
	return req.WithContext(context.WithValue(ctx, chi.RouteCtxKey, rctx))
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Handler tests for each mutating subscription route. Every subscription
// event is queued in the transaction of its change: the store's writers
// queue the lifecycle events, and the service queues the plan change's event
// through Store.EnqueueEventTx, which the memStore records. The real-Postgres tests
// (outbox_in_tx_integration_test.go, lifecycle_outbox_integration_test.go)
// check that each event commits with its change.
// ---------------------------------------------------------------------------

// capturedEvent is one event the memStore recorded.
type capturedEvent struct {
	tenantID  string
	eventType string
	payload   map[string]any
}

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

func TestHandler_SchedulePlanChange_QueuesPendingChangeScheduled(t *testing.T) {
	ctx := context.Background()
	tenantID := "t1"

	store := newMemStore()
	subID := seedSub(t, store, tenantID, "cus_1", "plan_old")
	svc := NewService(store, nil)

	plans := &plansMock{plans: map[string]domain.Plan{
		"plan_old": {ID: "plan_old", Name: "Basic", BaseAmountCents: 1000, Currency: "USD", BaseBillTiming: domain.BillInAdvance},
		"plan_new": {ID: "plan_new", Name: "Pro", BaseAmountCents: 3000, Currency: "USD", BaseBillTiming: domain.BillInAdvance},
	}}
	svc.SetPlanReader(plans)
	h := NewHandler(svc)

	body, _ := json.Marshal(PlanChangeInput{PlanID: "plan_new"})
	rr := httptest.NewRecorder()
	h.schedulePlanChange(rr, planChangeRequest(auth.WithTenantID(ctx, tenantID), http.MethodPost, subID, body))
	if rr.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200. body=%s", rr.Code, rr.Body.String())
	}

	ev, ok := store.firstEvent(domain.EventSubscriptionPendingChangeScheduled)
	if !ok {
		t.Fatalf("expected %s, got types=%v", domain.EventSubscriptionPendingChangeScheduled, eventTypes(store.events))
	}
	if sub := eventSubscription(t, ev.eventType, ev.payload); sub["plan_id"] != "plan_old" || sub["pending_plan_id"] != "plan_new" {
		t.Errorf("plan_id, pending_plan_id: got %v, %v; want plan_old, plan_new", sub["plan_id"], sub["pending_plan_id"])
	}
	// No other event is queued: the intent is observable, but the plan has
	// not changed yet.
	if got := eventTypes(store.events); len(got) != 1 {
		t.Errorf("events queued: %v, want only %s", got, domain.EventSubscriptionPendingChangeScheduled)
	}
}

// TestHandler_CancelScheduledPlanChange_ClearsTheChange: canceling a
// scheduled plan change clears it from the subscription, and the answer is
// the subscription. The store queues subscription.pending_change.canceled in
// the clear's transaction, only when it canceled a change
// (TestCancelPendingPlanChange_EventOnlyWhenAChangeIsCanceled).
func TestHandler_CancelScheduledPlanChange_ClearsTheChange(t *testing.T) {
	ctx := context.Background()
	tenantID := "t1"

	store := newMemStore()
	subID := seedSub(t, store, tenantID, "cus_1", "plan_old")
	svc := NewService(store, nil)

	plans := &plansMock{plans: map[string]domain.Plan{
		"plan_old": {ID: "plan_old", Name: "Basic", BaseAmountCents: 1000, Currency: "USD", BaseBillTiming: domain.BillInAdvance},
		"plan_new": {ID: "plan_new", Name: "Pro", BaseAmountCents: 3000, Currency: "USD", BaseBillTiming: domain.BillInAdvance},
	}}

	svc.SetPlanReader(plans)

	// Stage a scheduled change first, through the service, so the cancel
	// has something to clear.
	if _, err := svc.SchedulePlanChange(ctx, tenantID, subID, PlanChangeInput{PlanID: "plan_new"}); err != nil {
		t.Fatalf("stage scheduled change: %v", err)
	}

	h := NewHandler(svc)
	rr := httptest.NewRecorder()
	h.cancelScheduledPlanChange(rr, planChangeRequest(auth.WithTenantID(ctx, tenantID), http.MethodDelete, subID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200. body=%s", rr.Code, rr.Body.String())
	}

	var got domain.Subscription
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.ID != subID || got.PlanID != "plan_old" || got.PendingPlanID != "" || got.PendingPlanEffectiveAt != nil {
		t.Errorf("subscription %+v, want %s on plan_old with no change scheduled", got, subID)
	}
}

func eventTypes(events []capturedEvent) []string {
	out := make([]string, 0, len(events))
	for _, e := range events {
		out = append(out, e.eventType)
	}
	return out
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

// TestHandler_NothingToUndo_WritesNoAudit: clearing a cancel that is not
// scheduled, or canceling a plan change that is not scheduled, answers 200
// with the subscription and changes nothing. So it writes no
// audit entry. The store writes nothing either, so it queues no
// subscription.cancel_cleared or .pending_change.canceled
// (TestLifecycleEvents_ContextEndsAfterCommit_EventIsQueued,
// TestCancelPendingPlanChange_EventOnlyWhenAChangeIsCanceled).
func TestHandler_NothingToUndo_WritesNoAudit(t *testing.T) {
	cases := []struct {
		name string
		path string // after /subscriptions/{id}
		call func(h *Handler, w http.ResponseWriter, r *http.Request)
	}{
		{"clear scheduled cancel, none scheduled", "/scheduled-cancel", (*Handler).clearScheduledCancel},
		{"cancel plan change, none scheduled", "/scheduled-plan-change", (*Handler).cancelScheduledPlanChange},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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

			req := httptest.NewRequest(http.MethodDelete, "/subscriptions/"+subID+tc.path, nil)
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("id", subID)
			req = req.WithContext(auth.WithTenantID(
				context.WithValue(ctx, chi.RouteCtxKey, rctx),
				tenantID,
			))
			rr := httptest.NewRecorder()
			tc.call(h, rr, req)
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
		})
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
