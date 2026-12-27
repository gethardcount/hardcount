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

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/gethardcount/hardcount/internal/api/middleware"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/request/requesttest"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
	"github.com/gethardcount/hardcount/internal/webhook"
)

// A plan move that loses a database deadlock answers 409 concurrent_change,
// and the idempotency layer does not store it. The same
// request with the same Idempotency-Key then runs again and makes the change
// once (ADR-136).
//
// The subscription store, its transactions, the idempotency middleware and
// the webhook outbox are real Postgres. deadlockOnceStore makes the first
// transaction of the change fail with SQLSTATE 40P01, as Postgres fails the
// side it stops to break a deadlock.
//
// Mutation-verify: drop respond.ConcurrentChangeAsConflict from the plan
// handler: the first answer is a 500, and the same key replays it.

// errDeadlockLost is the error Postgres gives the transaction it stops to
// break a deadlock, wrapped as the writer that met it wraps it.
func errDeadlockLost() error {
	return fmt.Errorf("allocate invoice number: %w", &pgconn.PgError{Severity: "ERROR", Code: "40P01", Message: "deadlock detected"})
}

// deadlockOnceStore is the real store, except that the first cancel of a
// record, when armed, loses a deadlock.
type deadlockOnceStore struct {
	*PostgresStore
	cancel atomic.Bool
}

// CancelTx runs the real cancel. When armed, its bill step fails as a write
// that lost a deadlock does, so the flip it made is rolled back.
func (s *deadlockOnceStore) CancelTx(ctx context.Context, tx *sql.Tx, id string, expected PeriodSnapshot, at time.Time, billFn func(tx *sql.Tx, canceled domain.Subscription) error) (domain.Subscription, error) {
	if s.cancel.CompareAndSwap(true, false) {
		billFn = func(*sql.Tx, domain.Subscription) error { return errDeadlockLost() }
	}
	return s.PostgresStore.CancelTx(ctx, tx, id, expected, at, billFn)
}

// subRig is one customer's active subscription on a monthly plan, for June
// 2026, served by the handler. The store, its
// transactions and its locks are real Postgres.
type subRig struct {
	ctx      context.Context
	db       *postgres.DB
	tenantID string
	store    *PostgresStore
	h        *Handler
	subID    string
	custID   string
	otherID  string // a second plan, to move the customer to
}

func newSubRig(t *testing.T, db *postgres.DB, name string) *subRig {
	t.Helper()
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, name)
	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_sub_rig", DisplayName: "Sub Rig",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	plan := createPlanPricing(t, db, ctx, tenantID, domain.Plan{
		Code: "basic", Name: "Basic", Currency: "USD",
		Status: domain.PlanActive,
	})
	other := createPlanPricing(t, db, ctx, tenantID, domain.Plan{
		Code: "other", Name: "Other", Currency: "USD",
		Status: domain.PlanActive,
	})
	store := NewPostgresStore(db)
	sub, err := store.Create(ctx, tenantID, domain.Subscription{
		Code: "sub-rig", DisplayName: "sub-rig", CustomerID: cust.ID,
		Status:                    domain.SubscriptionActive,
		StartedAt:                 &proPeriodStart,
		CurrentBillingPeriodStart: &proPeriodStart,
		CurrentBillingPeriodEnd:   &proPeriodEnd,
		PlanID:                    plan.ID,
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	svc := NewTestService(store, nil)
	svc.SetCustomerReader(customer.NewPostgresStore(db))
	svc.SetPlanReader(pricing.NewPostgresStore(db))
	return &subRig{ctx: ctx, db: db, tenantID: tenantID, store: store, h: testparts.Fill(NewHandler(svc)), subID: sub.ID, custID: cust.ID, otherID: other.ID}
}

// deadlockRig is a subRig whose store loses one deadlock, behind the
// idempotency middleware and the handler's own routes.
type deadlockRig struct {
	*subRig
	store *deadlockOnceStore
	srv   http.Handler
}

func newDeadlockRig(t *testing.T, db *postgres.DB, name string) *deadlockRig {
	t.Helper()
	r := newSubRig(t, db, name)
	r.store.SetOutboxEnqueuer(webhook.NewOutboxStore(db))
	ds := &deadlockOnceStore{PostgresStore: r.store}
	r.h.svc.store = ds
	plan := chi.NewRouter()
	plan.Mount("/customers/{id}/plan", r.h.CustomerPlanRoutes())
	return &deadlockRig{subRig: r, store: ds, srv: requesttest.Root(middleware.Idempotency(db, nil)(plan))}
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

// events counts the eventType outbox rows about the rig's subscription,
// read under the tenant's row-level security.
func (r *deadlockRig) events(t *testing.T, eventType string) int {
	t.Helper()
	tx, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var n int
	if err := tx.QueryRowContext(r.ctx, `SELECT count(*) FROM webhook_outbox WHERE event_type = $1 AND payload->'subscription'->>'id' = $2`,
		eventType, r.subID).Scan(&n); err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	return n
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
	r := newDeadlockRig(t, db, "Deadlock Move")
	r.store.cancel.Store(true)
	path := "/customers/" + r.custID + "/plan"
	move := map[string]any{"plan_id": r.otherID}

	wantConcurrentChange(t, r.send(t, http.MethodPost, path, "idem-deadlock-move", move))
	if sub, err := r.store.Get(r.ctx, r.tenantID, r.subID); err != nil || sub.Status != domain.SubscriptionActive {
		t.Fatalf("after the lost move: status %q (err %v), want active", sub.Status, err)
	}
	if n := r.events(t, domain.EventSubscriptionCanceled); n != 0 {
		t.Fatalf("%d subscription.canceled rows after the lost move, want 0", n)
	}

	wantRanAgain(t, r.send(t, http.MethodPost, path, "idem-deadlock-move", move), http.StatusOK)
	if sub, err := r.store.Get(r.ctx, r.tenantID, r.subID); err != nil || sub.Status != domain.SubscriptionCanceled {
		t.Fatalf("after the resend: status %q (err %v), want canceled", sub.Status, err)
	}
	if n := r.events(t, domain.EventSubscriptionCanceled); n != 1 {
		t.Fatalf("%d subscription.canceled rows, want 1", n)
	}

	// The 200 is stored: a third send replays it and moves nothing again.
	if rr := r.send(t, http.MethodPost, path, "idem-deadlock-move", move); rr.Code != http.StatusOK || rr.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("third send: %d (replayed=%q), want the stored 200", rr.Code, rr.Header().Get("Idempotent-Replayed"))
	}
	if n := r.events(t, domain.EventSubscriptionCanceled); n != 1 {
		t.Fatalf("%d subscription.canceled rows after the replay, want 1", n)
	}
}
