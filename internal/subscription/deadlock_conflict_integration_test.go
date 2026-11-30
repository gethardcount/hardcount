package subscription

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/gethardcount/hardcount/internal/api/middleware"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/request/requesttest"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/webhook"
)

// A cancel or a plan change that loses a database deadlock answers 409
// concurrent_change, and the idempotency layer does not store it. The same
// request with the same Idempotency-Key then runs again and makes the change
// once (ADR-136).
//
// The subscription store, its transactions, the idempotency middleware and
// the webhook outbox are real Postgres. deadlockOnceStore makes the first
// transaction of the change fail with SQLSTATE 40P01, as Postgres fails the
// side it stops to break a deadlock.
//
// Mutation-verify: drop respond.ConcurrentChangeAsConflict from the cancel handler
// (cancel) or from schedulePlanChange (schedule_plan_change): the first
// answer is a 500, and the same key replays it.

// errDeadlockLost is the error Postgres gives the transaction it stops to
// break a deadlock, wrapped as the writer that met it wraps it.
func errDeadlockLost() error {
	return fmt.Errorf("mint invoice number on cancel: %w", &pgconn.PgError{Severity: "ERROR", Code: "40P01", Message: "deadlock detected"})
}

// deadlockOnceStore is the real store, except that the first cancel or the
// first WithTenantTx, whichever is armed, loses a deadlock.
type deadlockOnceStore struct {
	*PostgresStore
	cancel, tx atomic.Bool
}

// CancelAtomicWithBill runs the real cancel transaction. When armed, its
// bill step fails as a write that lost a deadlock does, so the flip it made
// is rolled back.
func (s *deadlockOnceStore) CancelAtomicWithBill(ctx context.Context, tenantID, id string, expected PeriodSnapshot, at time.Time, billFn func(tx *sql.Tx, canceled domain.Subscription) error) (domain.Subscription, error) {
	if s.cancel.CompareAndSwap(true, false) {
		billFn = func(*sql.Tx, domain.Subscription) error { return errDeadlockLost() }
	}
	return s.PostgresStore.CancelAtomicWithBill(ctx, tenantID, id, expected, at, billFn)
}

// WithTenantTx opens the real transaction. When armed, its first statement
// fails, before fn runs.
func (s *deadlockOnceStore) WithTenantTx(ctx context.Context, tenantID string, fn func(tx *sql.Tx) error) error {
	if s.tx.CompareAndSwap(true, false) {
		fn = func(*sql.Tx) error { return errDeadlockLost() }
	}
	return s.PostgresStore.WithTenantTx(ctx, tenantID, fn)
}

// deadlockRig is a planRaceRig whose store loses one deadlock, behind the
// idempotency middleware and the handler's own routes.
type deadlockRig struct {
	*planRaceRig
	store *deadlockOnceStore
	srv   http.Handler
}

func newDeadlockRig(t *testing.T, db *postgres.DB, name string) *deadlockRig {
	t.Helper()
	r := newPlanRaceRig(t, db, name)
	r.store.SetOutboxEnqueuer(webhook.NewOutboxStore(db))
	ds := &deadlockOnceStore{PostgresStore: r.store}
	r.h.svc.store = ds
	return &deadlockRig{planRaceRig: r, store: ds, srv: requesttest.Root(middleware.Idempotency(db, nil)(r.h.Routes()))}
}

// send serves one request at proNow with the Idempotency-Key key.
func (r *deadlockRig) send(t *testing.T, method, path, key string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	ctx := clock.WithEffectiveNow(auth.WithCaller(r.ctx, auth.Caller{TenantID: r.tenantID, KeyID: "key_test"}), proNow)
	rr := httptest.NewRecorder()
	r.srv.ServeHTTP(rr, req.WithContext(ctx))
	return rr
}

// events counts the eventType outbox rows about the rig's subscription.
func (r *deadlockRig) events(t *testing.T, eventType string) int {
	t.Helper()
	return len((&eventRig{planRaceRig: r.planRaceRig}).events(t, eventType, r.subID))
}

// wantConcurrentChange checks the deadlock loser's answer: 409
// concurrent_change, answered by the handler, not replayed.
func wantConcurrentChange(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &env)
	if rr.Code != http.StatusConflict || env.Error.Code != "concurrent_change" {
		t.Fatalf("deadlock loser: %d %s, want 409 concurrent_change", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("Idempotent-Replayed") != "" {
		t.Fatalf("deadlock loser answered from the idempotency cache")
	}
}

// wantRanAgain checks the resend's answer: want, from the handler, not
// replayed from the cache.
func wantRanAgain(t *testing.T, rr *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rr.Code != want || rr.Header().Get("Idempotent-Replayed") != "" {
		t.Fatalf("resend with the same key: %d (replayed=%q) %s, want %d from the handler",
			rr.Code, rr.Header().Get("Idempotent-Replayed"), rr.Body.String(), want)
	}
}

func TestDeadlockLoss_AnswersConflict_NotStored(t *testing.T) {
	db := testutil.SetupTestDB(t)

	t.Run("cancel", func(t *testing.T) {
		r := newDeadlockRig(t, db, "Deadlock Cancel")
		r.store.cancel.Store(true)
		path := "/" + r.subID + "/cancel"

		wantConcurrentChange(t, r.send(t, http.MethodPost, path, "idem-deadlock-cancel", nil))
		if sub, err := r.store.Get(r.ctx, r.tenantID, r.subID); err != nil || sub.Status != domain.SubscriptionActive {
			t.Fatalf("after the lost cancel: status %q (err %v), want active", sub.Status, err)
		}
		if n := r.events(t, domain.EventSubscriptionCanceled); n != 0 {
			t.Fatalf("%d subscription.canceled rows after the lost cancel, want 0", n)
		}

		wantRanAgain(t, r.send(t, http.MethodPost, path, "idem-deadlock-cancel", nil), http.StatusOK)
		if sub, err := r.store.Get(r.ctx, r.tenantID, r.subID); err != nil || sub.Status != domain.SubscriptionCanceled {
			t.Fatalf("after the resend: status %q (err %v), want canceled", sub.Status, err)
		}
		if n := r.events(t, domain.EventSubscriptionCanceled); n != 1 {
			t.Fatalf("%d subscription.canceled rows, want 1", n)
		}

		// The 200 is stored: a third send replays it and cancels nothing again.
		if rr := r.send(t, http.MethodPost, path, "idem-deadlock-cancel", nil); rr.Code != http.StatusOK || rr.Header().Get("Idempotent-Replayed") != "true" {
			t.Fatalf("third send: %d (replayed=%q), want the stored 200", rr.Code, rr.Header().Get("Idempotent-Replayed"))
		}
		if n := r.events(t, domain.EventSubscriptionCanceled); n != 1 {
			t.Fatalf("%d subscription.canceled rows after the replay, want 1", n)
		}
	})

	t.Run("schedule_plan_change", func(t *testing.T) {
		// A plan change from basic to pro, scheduled for the end of June.
		r := newDeadlockRig(t, db, "Deadlock Plan Change")
		r.store.tx.Store(true)
		path := "/" + r.subID + "/schedule-plan-change"
		body := PlanChangeInput{PlanID: r.plans["pro"].ID}

		wantConcurrentChange(t, r.send(t, http.MethodPost, path, "idem-deadlock-plan", body))
		if sub := r.sub(t, r.subID); sub.PendingPlanID != "" {
			t.Fatalf("after the lost change: plan %s scheduled, want none", sub.PendingPlanID)
		}
		if n := r.events(t, domain.EventSubscriptionPendingChangeScheduled); n != 0 {
			t.Fatalf("%d subscription.pending_change.scheduled rows after the lost change, want 0", n)
		}

		wantRanAgain(t, r.send(t, http.MethodPost, path, "idem-deadlock-plan", body), http.StatusOK)
		if sub := r.sub(t, r.subID); sub.PendingPlanID != r.plans["pro"].ID {
			t.Fatalf("after the resend: plan %q scheduled, want pro", sub.PendingPlanID)
		}
		if n := r.events(t, domain.EventSubscriptionPendingChangeScheduled); n != 1 {
			t.Fatalf("%d subscription.pending_change.scheduled rows, want 1", n)
		}
	})
}
