package subscription

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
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
	"github.com/gethardcount/hardcount/internal/customer"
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
// Log is the first step after the commit: it ends the request's context.
type stopAfterCommit struct {
	mu   sync.Mutex
	stop context.CancelFunc
}

func (s *stopAfterCommit) set(stop context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stop = stop
}

func (s *stopAfterCommit) Log(context.Context, string, string, string, string, string, map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stop != nil {
		s.stop()
	}
	return nil
}

func (s *stopAfterCommit) LogInTx(context.Context, *sql.Tx, audit.Entry) error { return nil }

func (s *stopAfterCommit) Query(context.Context, string, audit.QueryFilter) ([]domain.AuditEntry, int, error) {
	return nil, 0, nil
}

// subRig is one customer's active subscription on a monthly plan billed in
// advance, for June 2026, served by the handler. The store, its
// transactions and its locks are real Postgres.
type subRig struct {
	ctx      context.Context
	db       *postgres.DB
	tenantID string
	store    *PostgresStore
	h        *Handler
	subID    string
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
		Code: "basic", Name: "Basic", Currency: "USD", BillingInterval: domain.BillingMonthly,
		BaseAmountCents: 3000, BaseBillTiming: domain.BillInAdvance, Status: domain.PlanActive,
	})
	store := NewPostgresStore(db)
	sub, err := store.Create(ctx, tenantID, domain.Subscription{
		Code: "sub-rig", DisplayName: "sub-rig", CustomerID: cust.ID,
		Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
		StartedAt:                 &proPeriodStart,
		CurrentBillingPeriodStart: &proPeriodStart,
		CurrentBillingPeriodEnd:   &proPeriodEnd,
		NextBillingAt:             &proPeriodEnd,
		PlanID:                    plan.ID,
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	return &subRig{ctx: ctx, db: db, tenantID: tenantID, store: store, h: NewHandler(NewService(store, nil)), subID: sub.ID}
}

// eventRig is a subRig whose webhook events are wired as the router wires
// them.
type eventRig struct {
	*subRig
	stopper *stopAfterCommit
}

func newEventRig(t *testing.T, db *postgres.DB, name string) *eventRig {
	t.Helper()
	r := newSubRig(t, db, name)
	r.store.SetOutboxEnqueuer(webhook.NewOutboxStore(db))
	stopper := &stopAfterCommit{}
	r.h.SetAuditLogger(stopper)
	r.h.svc.SetAuditLogger(stopper)
	return &eventRig{subRig: r, stopper: stopper}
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
