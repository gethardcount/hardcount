package subscription

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/webhook"
)

// Every subscription event is queued in the transaction of the change it
// reports (ADR-040), so the change and its event commit together. Each test
// here ends the request's context right after the change commits, the way a
// deploy, a dropped connection or the route timeout does, and checks that the
// event was saved anyway: once, with the subscription as GET returns it after
// the commit (ADR-131).
//
// The subscription store, its transactions and the webhook outbox are real
// Postgres.

// stopAfterCommit is the audit logger of the handler and the service. Every
// change here writes its audit row right after its transaction commits, so
// Log is the first step after the commit: it ends the request's context. It
// also keeps the metadata action of each row, for the tests that count them.
type stopAfterCommit struct {
	mu      sync.Mutex
	stop    context.CancelFunc
	actions []string
}

func (s *stopAfterCommit) set(stop context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stop = stop
}

func (s *stopAfterCommit) Log(_ context.Context, _, _, _, _, _ string, metadata map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	action, _ := metadata["action"].(string)
	s.actions = append(s.actions, action)
	if s.stop != nil {
		s.stop()
	}
	return nil
}

// logged returns how many audit rows with metadata action were written.
func (s *stopAfterCommit) logged(action string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, a := range s.actions {
		if a == action {
			n++
		}
	}
	return n
}

func (s *stopAfterCommit) LogInTx(context.Context, *sql.Tx, audit.Entry) error { return nil }

func (s *stopAfterCommit) Query(context.Context, string, audit.QueryFilter) ([]domain.AuditEntry, int, error) {
	return nil, 0, nil
}

// eventRig is a planRaceRig whose webhook events are wired as the router
// wires them.
type eventRig struct {
	*planRaceRig
	stopper *stopAfterCommit
}

func newEventRig(t *testing.T, db *postgres.DB, name string) *eventRig {
	t.Helper()
	r := newPlanRaceRig(t, db, name)
	r.store.SetOutboxEnqueuer(webhook.NewOutboxStore(db))
	stopper := &stopAfterCommit{}
	r.h.SetAuditLogger(stopper)
	r.h.svc.SetAuditLogger(stopper)
	return &eventRig{planRaceRig: r, stopper: stopper}
}

// handlerCall is one handler method.
type handlerCall func(*Handler, http.ResponseWriter, *http.Request)

// call sends one request at `at` whose context ends at its first step after
// the commit (stopAfterCommit). params are chi URL parameters, in pairs.
func (r *eventRig) call(t *testing.T, at time.Time, handle handlerCall, body any, params ...string) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithCancel(clock.WithEffectiveNow(auth.WithTenantID(r.ctx, r.tenantID), at))
	defer cancel()
	r.stopper.set(cancel)
	defer r.stopper.set(nil)
	return r.serve(t, ctx, handle, body, params...)
}

// serve sends one request with ctx, which nothing ends early.
func (r *eventRig) serve(t *testing.T, ctx context.Context, handle handlerCall, body any, params ...string) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(http.MethodPost, "/", rd)
	rctx := chi.NewRouteContext()
	for i := 0; i+1 < len(params); i += 2 {
		rctx.URLParams.Add(params[i], params[i+1])
	}
	req = req.WithContext(context.WithValue(ctx, chi.RouteCtxKey, rctx))
	rr := httptest.NewRecorder()
	handle(r.h, rr, req)
	return rr
}

// events returns the data of the tenant's eventType outbox rows about
// subscription subID, read under its row-level security.
func (r *eventRig) events(t *testing.T, eventType, subID string) []map[string]any {
	t.Helper()
	tx, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	rows, err := tx.QueryContext(r.ctx, `SELECT payload FROM webhook_outbox WHERE event_type = $1`, eventType)
	if err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan outbox: %v", err)
		}
		var data map[string]any
		if err := json.Unmarshal(raw, &data); err != nil {
			t.Fatalf("decode outbox payload: %v", err)
		}
		sub, _ := data[domain.WebhookResourceSubscription].(map[string]any)
		if sub["id"] != subID {
			continue
		}
		out = append(out, data)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	return out
}

// checkOneEvent checks that exactly one eventType row is queued for subID,
// and that it carries the subscription as GET returns it now, with extra
// beside it and nothing else: no item_id, and no items in the subscription.
func (r *eventRig) checkOneEvent(t *testing.T, eventType, subID string, extra map[string]any) {
	t.Helper()
	got := r.events(t, eventType, subID)
	switch {
	case len(got) == 0:
		t.Errorf("0 %s rows, want 1: the change committed, so its event must be saved with it", eventType)
		return
	case len(got) > 1:
		t.Errorf("%d %s rows, want 1: one change sends one event", len(got), eventType)
		return
	}
	eventSubscription(t, eventType, got[0])
	sub, err := r.store.Get(r.ctx, r.tenantID, subID)
	if err != nil {
		t.Fatalf("get subscription: %v", err)
	}
	enc, err := json.Marshal(domain.SubscriptionWebhookData(sub, extra))
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	if err := json.Unmarshal(enc, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got[0], want) {
		t.Errorf("%s data differs from the subscription the change committed:\n got %v\nwant %v", eventType, got[0], want)
	}
}

// checkStatus checks a response's status code.
func checkStatus(t *testing.T, what string, rr *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rr.Code != want {
		t.Fatalf("%s: status %d, want %d. body=%s", what, rr.Code, want, rr.Body.String())
	}
}

// TestLifecycleEvents_ContextEndsAfterCommit_EventIsQueued: the operator's
// schedule and clear of a cancel. Each request's context ends right after its
// change commits, and the event is saved. A clear that changes nothing sends
// none.
func TestLifecycleEvents_ContextEndsAfterCommit_EventIsQueued(t *testing.T) {
	db := testutil.SetupTestDB(t)
	r := newEventRig(t, db, "Outbox Lifecycle Ends")
	sub := []string{"id", r.subID}

	checkStatus(t, "schedule cancel", r.call(t, proNow, (*Handler).scheduleCancel, nil, sub...), http.StatusOK)
	r.checkOneEvent(t, domain.EventSubscriptionCancelScheduled, r.subID, nil)

	checkStatus(t, "clear scheduled cancel", r.call(t, proNow, (*Handler).clearScheduledCancel, nil, sub...), http.StatusOK)
	r.checkOneEvent(t, domain.EventSubscriptionCancelCleared, r.subID, nil)
	checkStatus(t, "clear again", r.call(t, proNow, (*Handler).clearScheduledCancel, nil, sub...), http.StatusOK)
	r.checkOneEvent(t, domain.EventSubscriptionCancelCleared, r.subID, nil)
}

// TestPlanChangeEvent_ContextEndsAfterCommit_EventIsQueued: a plan change's
// request context ends right after the change commits, and
// subscription.pending_change.scheduled is saved.
func TestPlanChangeEvent_ContextEndsAfterCommit_EventIsQueued(t *testing.T) {
	db := testutil.SetupTestDB(t)
	r := newEventRig(t, db, "Outbox Plan Change Ends")

	checkStatus(t, "schedule plan change", r.call(t, proNow, (*Handler).schedulePlanChange, PlanChangeInput{PlanID: r.plans["meter-a"].ID}, "id", r.subID), http.StatusOK)
	r.checkOneEvent(t, domain.EventSubscriptionPendingChangeScheduled, r.subID, nil)
}

// cancelPending sends DELETE /v1/subscriptions/{id}/scheduled-plan-change at
// proNow, with a context nothing ends early.
func (r *eventRig) cancelPending(t *testing.T, h *Handler) *httptest.ResponseRecorder {
	t.Helper()
	ctx := clock.WithEffectiveNow(auth.WithTenantID(r.ctx, r.tenantID), proNow)
	saved := r.h
	r.h = h
	defer func() { r.h = saved }()
	return r.serve(t, ctx, (*Handler).cancelScheduledPlanChange, nil, "id", r.subID)
}

// schedulePro schedules the rig's basic subscription onto the pro plan at
// the period end.
func (r *eventRig) schedulePro(t *testing.T) {
	t.Helper()
	ctx := clock.WithEffectiveNow(r.ctx, proNow)
	if _, err := schedulePending(ctx, r.store, r.tenantID, r.subID, r.plans["pro"].ID, proPeriodEnd); err != nil {
		t.Fatalf("schedule the plan change: %v", err)
	}
}

// applyFirst is the subscription store, except that ClearPendingPlan first
// runs apply: a concurrent writer that commits between the service's read of
// the subscription and the clear (playbook test 3).
type applyFirst struct {
	*PostgresStore
	apply func()
}

func (s *applyFirst) ClearPendingPlan(ctx context.Context, tenantID, subscriptionID string) (domain.Subscription, error) {
	s.apply()
	return s.PostgresStore.ClearPendingPlan(ctx, tenantID, subscriptionID)
}

// checkCancelAudits checks that the handler wrote want audit rows for a
// canceled plan change: one for each change a cancel really canceled, the
// same count as the events.
func (r *eventRig) checkCancelAudits(t *testing.T, want int, why string) {
	t.Helper()
	if got := r.stopper.logged(domain.SubAuditPendingPlanChangeCanceled); got != want {
		t.Errorf("%d %s audit rows, want %d: %s", got, domain.SubAuditPendingPlanChangeCanceled, want, why)
	}
}

// TestCancelPendingPlanChange_EventOnlyWhenAChangeIsCanceled:
// subscription.pending_change.canceled says a scheduled plan change was
// canceled, so it is sent once for each change that really was, and never
// for a cancel that changed nothing. The audit row, which the activity
// timeline shows, follows the same rule.
func TestCancelPendingPlanChange_EventOnlyWhenAChangeIsCanceled(t *testing.T) {
	db := testutil.SetupTestDB(t)

	t.Run("nothing scheduled", func(t *testing.T) {
		r := newEventRig(t, db, "Outbox Pending Nothing")
		checkStatus(t, "cancel", r.cancelPending(t, r.h), http.StatusOK)
		if got := r.events(t, domain.EventSubscriptionPendingChangeCanceled, r.subID); len(got) != 0 {
			t.Errorf("%d pending_change.canceled rows, want 0: nothing was scheduled", len(got))
		}
		r.checkCancelAudits(t, 0, "nothing was scheduled")
	})

	t.Run("canceled twice", func(t *testing.T) {
		r := newEventRig(t, db, "Outbox Pending Twice")
		r.schedulePro(t)
		checkStatus(t, "cancel", r.cancelPending(t, r.h), http.StatusOK)
		checkStatus(t, "cancel again", r.cancelPending(t, r.h), http.StatusOK)
		r.checkOneEvent(t, domain.EventSubscriptionPendingChangeCanceled, r.subID, nil)
		r.checkCancelAudits(t, 1, "the second cancel found nothing scheduled")
	})

	t.Run("two cancels at once", func(t *testing.T) {
		r := newEventRig(t, db, "Outbox Pending Concurrent")
		r.schedulePro(t)
		// Hold the subscription row, as a writer in the middle of a change
		// does, so both cancels read the scheduled change before either
		// clears it.
		tx, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		committed := false
		defer func() {
			if !committed {
				postgres.Rollback(tx)
			}
		}()
		if _, err := r.store.LockForPlanChangeTx(r.ctx, tx, r.tenantID, r.subID); err != nil {
			t.Fatalf("lock subscription: %v", err)
		}
		out := make([]*httptest.ResponseRecorder, 2)
		var wg sync.WaitGroup
		for i := range out {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx := clock.WithEffectiveNow(auth.WithTenantID(r.ctx, r.tenantID), proNow)
				out[i] = r.serve(t, ctx, (*Handler).cancelScheduledPlanChange, nil, "id", r.subID)
			}()
		}
		testutil.WaitForLockWaiters(t, r.ctx, testutil.AdminPool(t), "subscription", len(out))
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
		committed = true
		wg.Wait()
		for i, rr := range out {
			checkStatus(t, "cancel "+string(rune('A'+i)), rr, http.StatusOK)
		}
		r.checkOneEvent(t, domain.EventSubscriptionPendingChangeCanceled, r.subID, nil)
		r.checkCancelAudits(t, 1, "one change was canceled, and the losing cancel found nothing scheduled")
	})

	t.Run("the change applied first", func(t *testing.T) {
		r := newEventRig(t, db, "Outbox Pending Applied First")
		r.schedulePro(t)
		// The billing run applies the change at the period end, between the
		// cancel's read of the subscription and its clear.
		racing := &applyFirst{PostgresStore: r.store, apply: func() {
			if _, err := r.store.ApplyDuePlanChange(r.ctx, r.tenantID, r.subID, proPeriodEnd, proPeriodEnd); err != nil {
				t.Errorf("apply the change: %v", err)
			}
		}}
		svc := NewService(racing, nil)
		svc.SetPlanReader(r.h.svc.plans)
		rr := r.cancelPending(t, NewHandler(svc))
		checkStatus(t, "cancel", rr, http.StatusConflict)
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil || body.Error.Code != "invalid_state" {
			t.Errorf("error %s, want code invalid_state", rr.Body.String())
		}
		if got := r.events(t, domain.EventSubscriptionPendingChangeCanceled, r.subID); len(got) != 0 {
			t.Errorf("%d pending_change.canceled rows, want 0: the change took effect, nothing was canceled", len(got))
		}
		r.checkOneEvent(t, domain.EventSubscriptionPendingChangeApplied, r.subID, map[string]any{
			"old_plan_id": r.plans["basic"].ID, "applied_at": proPeriodEnd,
		})
	})
}

// TestApplyDuePlanChange_OneEventPerApply: the period-end apply of a
// scheduled plan change queues one subscription.pending_change.applied for
// the subscription, naming the plan it left. A change not due yet is not
// applied and sends nothing, and an apply that finds nothing due (a stale
// caller, a second run) sends nothing either.
func TestApplyDuePlanChange_OneEventPerApply(t *testing.T) {
	db := testutil.SetupTestDB(t)

	for _, tc := range []struct {
		name string
		due  time.Time // when the change takes effect
		want int       // pending_change.applied rows after two applies
	}{
		{"change due", proPeriodEnd, 1},
		{"change not due yet", proPeriodEnd.AddDate(0, 1, 0), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newEventRig(t, db, "Outbox Applied "+tc.name)
			ctx := clock.WithEffectiveNow(r.ctx, proNow)
			if _, err := schedulePending(ctx, r.store, r.tenantID, r.subID, r.plans["pro"].ID, tc.due); err != nil {
				t.Fatalf("schedule the change: %v", err)
			}

			applied, err := r.store.ApplyDuePlanChange(r.ctx, r.tenantID, r.subID, proPeriodEnd, proPeriodEnd)
			if err != nil {
				t.Fatalf("apply: %v", err)
			}
			wantPlan, wantLeft := r.plans["basic"].ID, ""
			if tc.want == 1 {
				wantPlan, wantLeft = r.plans["pro"].ID, r.plans["basic"].ID
			}
			if applied.Subscription.PlanID != wantPlan || applied.OldPlanID != wantLeft {
				t.Errorf("apply = on %q, left %q; want on %q, left %q", applied.Subscription.PlanID, applied.OldPlanID, wantPlan, wantLeft)
			}
			if _, err := r.store.ApplyDuePlanChange(r.ctx, r.tenantID, r.subID, proPeriodEnd, proPeriodEnd); err != nil {
				t.Fatalf("apply again: %v", err)
			}

			if got := r.events(t, domain.EventSubscriptionPendingChangeApplied, r.subID); len(got) != tc.want {
				t.Errorf("%d pending_change.applied rows for the subscription, want %d", len(got), tc.want)
			}
			if tc.want == 1 {
				r.checkOneEvent(t, domain.EventSubscriptionPendingChangeApplied, r.subID, map[string]any{
					"old_plan_id": r.plans["basic"].ID, "applied_at": proPeriodEnd,
				})
			}
		})
	}
}

// failAfterEnqueue is the subscription store, except that EnqueueEventTx
// fails after it writes the event: a later write of the change's transaction
// that fails.
type failAfterEnqueue struct {
	*PostgresStore
	err error
}

func (s failAfterEnqueue) EnqueueEventTx(ctx context.Context, tx *sql.Tx, tenantID, subscriptionID, eventType string, extra map[string]any) error {
	if err := s.PostgresStore.EnqueueEventTx(ctx, tx, tenantID, subscriptionID, eventType, extra); err != nil {
		return err
	}
	return s.err
}

// TestPlanChangeEvent_RollsBackWithItsChange: a plan change's event is
// written on the change's transaction, so a change that rolls back leaves no
// event and nothing scheduled.
func TestPlanChangeEvent_RollsBackWithItsChange(t *testing.T) {
	db := testutil.SetupTestDB(t)
	r := newEventRig(t, db, "Outbox Plan Change Rollback")
	ctx := clock.WithEffectiveNow(r.ctx, proNow)
	errLater := errors.New("a later write of the change fails")
	svc := NewService(failAfterEnqueue{PostgresStore: r.store, err: errLater}, nil)
	svc.SetPlanReader(r.h.svc.plans)

	_, err := svc.SchedulePlanChange(ctx, r.tenantID, r.subID, PlanChangeInput{PlanID: r.plans["pro"].ID})
	if !errors.Is(err, errLater) {
		t.Fatalf("plan change: %v, want the later write's error", err)
	}
	if got := r.events(t, domain.EventSubscriptionPendingChangeScheduled, r.subID); len(got) != 0 {
		t.Errorf("%d pending_change.scheduled rows, want 0: the change rolled back", len(got))
	}
	if sub := r.sub(t, r.subID); sub.PendingPlanID != "" {
		t.Errorf("plan %s scheduled, want none: the change rolled back", sub.PendingPlanID)
	}
}
