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

// seedSubWithItem creates an active subscription on `initialPlan` with a
// 30-day period centered on now. For a test that needs fixed instants, use
// seedSubWithItemAt with the pro* window above.
func seedSubWithItem(t *testing.T, store *memStore, tenantID, custID, initialPlan string) (string, string) {
	t.Helper()
	now := time.Now().UTC()
	return seedSubWithItemAt(t, store, tenantID, custID, initialPlan, now.Add(-15*24*time.Hour), now.Add(15*24*time.Hour))
}

// seedSubWithItemAt is seedSubWithItem with an explicit billing period. Pair
// with a ctx bound to a fixed instant inside [periodStart, periodEnd] via
// clock.WithEffectiveNow.
func seedSubWithItemAt(t *testing.T, store *memStore, tenantID, custID, initialPlan string, periodStart, periodEnd time.Time) (string, string) {
	t.Helper()
	sub, err := store.CreateWithBill(context.Background(), tenantID, domain.Subscription{
		Code:        fmt.Sprintf("sub-%d", len(store.subs)+1),
		DisplayName: "Test Sub", CustomerID: custID,
		Status:                    domain.SubscriptionActive,
		BillingTime:               domain.BillingTimeCalendar,
		CurrentBillingPeriodStart: &periodStart,
		CurrentBillingPeriodEnd:   &periodEnd,
		Items:                     []domain.SubscriptionItem{{PlanID: initialPlan, Quantity: 1}},
	}, nil)
	if err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	return sub.ID, sub.Items[0].ID
}

// updateItemURL builds the route URL for the per-item PATCH handler and wires
// the chi context with {id, itemID} params so chi.URLParam resolves them.
func updateItemURL(ctx context.Context, subID, itemID string, body []byte) *http.Request {
	url := fmt.Sprintf("/subscriptions/%s/items/%s", subID, itemID)
	req := httptest.NewRequest(http.MethodPatch, url, bytes.NewReader(body))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", subID)
	rctx.URLParams.Add("itemID", itemID)
	return req.WithContext(context.WithValue(ctx, chi.RouteCtxKey, rctx))
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Handler tests for each mutating subscription route. Every subscription
// event is queued in the transaction of its change: the store's writers
// queue the lifecycle events, and the service queues the item events through
// Store.EnqueueEventTx, which the memStore records. The real-Postgres tests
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
	subID, _ := seedSubWithItem(t, store, tenantID, "cus_1", "plan_old")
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

func TestHandler_UpdateItem_ScheduledPlanChangeQueuesPendingChangeScheduled(t *testing.T) {
	ctx := context.Background()
	tenantID := "t1"

	store := newMemStore()
	subID, itemID := seedSubWithItem(t, store, tenantID, "cus_1", "plan_old")
	svc := NewService(store, nil)

	plans := &plansMock{plans: map[string]domain.Plan{
		"plan_old": {ID: "plan_old", Name: "Basic", BaseAmountCents: 1000, Currency: "USD", BaseBillTiming: domain.BillInAdvance},
		"plan_new": {ID: "plan_new", Name: "Pro", BaseAmountCents: 3000, Currency: "USD", BaseBillTiming: domain.BillInAdvance},
	}}
	svc.SetPlanReader(plans)
	h := NewHandler(svc)

	body, _ := json.Marshal(PlanChangeInput{NewPlanID: "plan_new"})
	req := updateItemURL(auth.WithTenantID(ctx, tenantID), subID, itemID, body)
	rr := httptest.NewRecorder()
	h.updateItem(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200. body=%s", rr.Code, rr.Body.String())
	}

	ev, ok := store.firstEvent(domain.EventSubscriptionPendingChangeScheduled)
	if !ok {
		t.Fatalf("expected %s, got types=%v", domain.EventSubscriptionPendingChangeScheduled, eventTypes(store.events))
	}
	if item := eventItem(t, ev.eventType, ev.payload, itemID); item["pending_plan_id"] != "plan_new" {
		t.Errorf("pending_plan_id: got %v, want plan_new", item["pending_plan_id"])
	}
	// No other event is queued: the intent is observable, but the item has
	// not changed yet.
	if got := eventTypes(store.events); len(got) != 1 {
		t.Errorf("events queued: %v, want only %s", got, domain.EventSubscriptionPendingChangeScheduled)
	}
}

// TestHandler_CancelPendingItemChange_ClearsTheChange: canceling a scheduled
// plan change clears it from the item. The store queues
// subscription.pending_change.canceled in the clear's transaction, only when
// it canceled a change (TestCancelPendingItemChange_EventOnlyWhenAChangeIsCanceled).
func TestHandler_CancelPendingItemChange_ClearsTheChange(t *testing.T) {
	ctx := context.Background()
	tenantID := "t1"

	store := newMemStore()
	subID, itemID := seedSubWithItem(t, store, tenantID, "cus_1", "plan_old")
	svc := NewService(store, nil)

	plans := &plansMock{plans: map[string]domain.Plan{
		"plan_old": {ID: "plan_old", Name: "Basic", BaseAmountCents: 1000, Currency: "USD", BaseBillTiming: domain.BillInAdvance},
		"plan_new": {ID: "plan_new", Name: "Pro", BaseAmountCents: 3000, Currency: "USD", BaseBillTiming: domain.BillInAdvance},
	}}

	svc.SetPlanReader(plans)

	// Stage a scheduled change first so CancelPendingItemChange has something
	// to clear, through the service, so the scheduled fields land on the item
	// row.
	if _, err := svc.SchedulePlanChange(ctx, tenantID, subID, itemID, PlanChangeInput{NewPlanID: "plan_new"}); err != nil {
		t.Fatalf("stage scheduled change: %v", err)
	}

	h := NewHandler(svc)

	req := httptest.NewRequest(http.MethodDelete, "/subscriptions/"+subID+"/items/"+itemID+"/pending-change", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", subID)
	rctx.URLParams.Add("itemID", itemID)
	req = req.WithContext(auth.WithTenantID(
		context.WithValue(ctx, chi.RouteCtxKey, rctx),
		tenantID,
	))
	rr := httptest.NewRecorder()
	h.cancelPendingItemChange(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200. body=%s", rr.Code, rr.Body.String())
	}

	var got domain.SubscriptionItem
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.ID != itemID || got.PlanID != "plan_old" || got.PendingPlanID != "" || got.PendingPlanEffectiveAt != nil {
		t.Errorf("item %+v, want %s on plan_old with no change scheduled", got, itemID)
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
	subID, _ := seedSubWithItem(t, store, tenantID, "cus_1", "plan_old")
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
	subID, _ := seedSubWithItem(t, store, tenantID, "cus_1", "plan_old")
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

// TestHandler_PauseCollection_SetsThePause covers the pause-collection PUT
// surface: the keep_as_draft body is accepted, the row picks up
// PauseCollection, and status remains active.
// subscription.collection_paused is queued in the pause's transaction
// (TestLifecycleEvents_ContextEndsAfterCommit_EventIsQueued).
func TestHandler_PauseCollection_SetsThePause(t *testing.T) {
	ctx := context.Background()
	tenantID := "t1"
	store := newMemStore()
	subID, _ := seedSubWithItem(t, store, tenantID, "cus_1", "plan_old")
	svc := NewService(store, nil)
	h := NewHandler(svc)

	body := bytes.NewBufferString(`{"behavior": "keep_as_draft"}`)
	req := httptest.NewRequest(http.MethodPut, "/subscriptions/"+subID+"/pause-collection", body)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", subID)
	req = req.WithContext(auth.WithTenantID(
		context.WithValue(ctx, chi.RouteCtxKey, rctx),
		tenantID,
	))

	rr := httptest.NewRecorder()
	h.pauseCollection(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200. body=%s", rr.Code, rr.Body.String())
	}

	var got domain.Subscription
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.PauseCollection == nil {
		t.Fatal("PauseCollection must be set on response")
	}
	if got.PauseCollection.Behavior != domain.PauseCollectionKeepAsDraft {
		t.Errorf("behavior: got %q, want %q", got.PauseCollection.Behavior, domain.PauseCollectionKeepAsDraft)
	}
	if got.Status != domain.SubscriptionActive {
		t.Errorf("status: got %q, want active (collection-pause must not flip status)", got.Status)
	}
}

// TestHandler_PauseCollection_RejectsBadInput verifies the validation chain
// surfaces 400 cleanly: empty behavior and unsupported behavior both fail at
// the service layer.
func TestHandler_PauseCollection_RejectsBadInput(t *testing.T) {
	ctx := context.Background()
	tenantID := "t1"
	store := newMemStore()
	subID, _ := seedSubWithItem(t, store, tenantID, "cus_1", "plan_old")
	svc := NewService(store, nil)
	h := NewHandler(svc)

	cases := []struct {
		name string
		body string
	}{
		{"empty body", `{}`},
		{"unsupported behavior", `{"behavior": "mark_uncollectible"}`},
		{"past resumes_at", `{"behavior": "keep_as_draft", "resumes_at": "2020-01-01T00:00:00Z"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, "/subscriptions/"+subID+"/pause-collection", bytes.NewBufferString(tc.body))
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("id", subID)
			req = req.WithContext(auth.WithTenantID(
				context.WithValue(ctx, chi.RouteCtxKey, rctx),
				tenantID,
			))
			rr := httptest.NewRecorder()
			h.pauseCollection(rr, req)
			if rr.Code < 400 || rr.Code >= 500 {
				t.Errorf("status: got %d, want 4xx. body=%s", rr.Code, rr.Body.String())
			}
		})
	}
}

// TestHandler_ResumeCollection_ClearsThePause covers the inverse: a sub with
// pause_collection set can have it cleared via DELETE.
// subscription.collection_resumed is queued in the resume's transaction
// (TestLifecycleEvents_ContextEndsAfterCommit_EventIsQueued).
func TestHandler_ResumeCollection_ClearsThePause(t *testing.T) {
	ctx := context.Background()
	tenantID := "t1"
	store := newMemStore()
	subID, _ := seedSubWithItem(t, store, tenantID, "cus_1", "plan_old")
	svc := NewService(store, nil)
	if _, err := svc.PauseCollection(ctx, tenantID, subID, PauseCollectionInput{
		Behavior: domain.PauseCollectionKeepAsDraft,
	}); err != nil {
		t.Fatalf("seed pause: %v", err)
	}
	h := NewHandler(svc)

	req := httptest.NewRequest(http.MethodDelete, "/subscriptions/"+subID+"/pause-collection", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", subID)
	req = req.WithContext(auth.WithTenantID(
		context.WithValue(ctx, chi.RouteCtxKey, rctx),
		tenantID,
	))
	rr := httptest.NewRecorder()
	h.resumeCollection(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200. body=%s", rr.Code, rr.Body.String())
	}

	var got domain.Subscription
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.PauseCollection != nil {
		t.Errorf("PauseCollection should be cleared, got %+v", got.PauseCollection)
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
	subID, _ := seedSubWithItem(t, store, tenantID, "cus_1", "plan_old")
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

// TestHandler_NothingToUndo_WritesNoAudit: resuming collection that is not
// paused, clearing a cancel that is not scheduled, or canceling a plan change
// that is not scheduled, answers 200 with the subscription (or the item) and
// changes nothing. So it writes no audit entry. The store writes nothing
// either, so it queues no subscription.collection_resumed, .cancel_cleared
// or .pending_change.canceled
// (TestLifecycleEvents_ContextEndsAfterCommit_EventIsQueued,
// TestCancelPendingItemChange_EventOnlyWhenAChangeIsCanceled).
func TestHandler_NothingToUndo_WritesNoAudit(t *testing.T) {
	cases := []struct {
		name string
		path string // after /subscriptions/{id}
		item bool   // the route names the item and answers with it
		call func(h *Handler, w http.ResponseWriter, r *http.Request)
	}{
		{"resume collection, not paused", "/pause-collection", false, (*Handler).resumeCollection},
		{"clear scheduled cancel, none scheduled", "/scheduled-cancel", false, (*Handler).clearScheduledCancel},
		{"cancel plan change, none scheduled", "/items/{itemID}/pending-change", true, (*Handler).cancelPendingItemChange},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tenantID := "t1"
			store := newMemStore()
			subID, itemID := seedSubWithItem(t, store, tenantID, "cus_1", "plan_old")
			before, err := store.Get(ctx, tenantID, subID)
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			wantID, wantUpdated := subID, before.UpdatedAt
			if tc.item {
				wantID, wantUpdated = itemID, before.Items[0].UpdatedAt
			}

			audits := &capturingAudit{}
			h := NewHandler(NewService(store, nil))
			h.SetAuditLogger(audits)

			req := httptest.NewRequest(http.MethodDelete, "/subscriptions/"+subID+tc.path, nil)
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("id", subID)
			if tc.item {
				rctx.URLParams.Add("itemID", itemID)
			}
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
			if got.ID != wantID || !got.UpdatedAt.Equal(wantUpdated) {
				t.Errorf("response: id %s updated_at %v, want %s unchanged at %v", got.ID, got.UpdatedAt, wantID, wantUpdated)
			}
			if len(audits.entries) != 0 {
				t.Errorf("audit entries %v, want none", audits.actions())
			}
		})
	}
}

// eventItem checks an item event against the payload rule (ADR-131) and
// returns the item it names from the subscription it carries.
func eventItem(t *testing.T, eventType string, data map[string]any, itemID string) map[string]any {
	t.Helper()
	if err := domain.CheckWebhookData(eventType, data); err != nil {
		t.Fatal(err)
	}
	if data["item_id"] != itemID {
		t.Fatalf("item_id: got %v, want %q", data["item_id"], itemID)
	}
	sub := data[domain.WebhookResourceSubscription].(map[string]any)
	items, _ := sub["items"].([]any)
	for _, it := range items {
		if m := it.(map[string]any); m["id"] == itemID {
			return m
		}
	}
	t.Fatalf("item %s is not in the subscription's items: %v", itemID, items)
	return nil
}
