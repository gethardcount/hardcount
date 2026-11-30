package subscription

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// memStore is an in-memory Store implementation used across the subscription
// package's unit tests. It does not enforce every invariant the postgres store
// does — it covers just the behaviour the service layer depends on (atomic
// transitions and the scheduled plan change).
type memStore struct {
	subs map[string]domain.Subscription
	// events records each EnqueueEventTx call: the events the service queues
	// on the change's tx. The store's own writers queue the lifecycle
	// events, which the real-Postgres tests check.
	events []capturedEvent
}

// EnqueueEventTx records the event with the subscription as the memStore
// holds it. WithTenantTx runs no real tx, so a failed change keeps it; the
// rollback is tested on Postgres.
func (m *memStore) EnqueueEventTx(ctx context.Context, _ *sql.Tx, tenantID, subscriptionID, eventType string, extra map[string]any) error {
	sub, err := m.Get(ctx, tenantID, subscriptionID)
	if err != nil {
		return err
	}
	m.events = append(m.events, capturedEvent{tenantID: tenantID, eventType: eventType, payload: domain.SubscriptionWebhookData(sub, extra)})
	return nil
}

// firstEvent returns the first recorded event of eventType.
func (m *memStore) firstEvent(eventType string) (capturedEvent, bool) {
	for _, e := range m.events {
		if e.eventType == eventType {
			return e, true
		}
	}
	return capturedEvent{}, false
}

func newMemStore() *memStore {
	return &memStore{subs: make(map[string]domain.Subscription)}
}

func (m *memStore) create(ctx context.Context, tenantID string, s domain.Subscription) (domain.Subscription, error) {
	for _, existing := range m.subs {
		if existing.TenantID == tenantID && existing.Code == s.Code {
			return domain.Subscription{}, fmt.Errorf("%w: subscription code %q", errs.ErrAlreadyExists, s.Code)
		}
	}
	s.ID = fmt.Sprintf("hc_sub_%d", len(m.subs)+1)
	s.TenantID = tenantID
	now := clock.Now(ctx)
	s.CreatedAt = now
	s.UpdatedAt = now
	m.subs[s.ID] = s
	return s, nil
}

func (m *memStore) CreateWithBill(ctx context.Context, tenantID string, s domain.Subscription, billFn func(tx *sql.Tx, created domain.Subscription) error) (domain.Subscription, error) {
	created, err := m.create(ctx, tenantID, s)
	if err != nil {
		return domain.Subscription{}, err
	}
	if billFn != nil {
		if err := billFn(nil, created); err != nil {
			// Simulate the tx rollback: the real store does not persist the
			// subscription when billFn fails.
			delete(m.subs, created.ID)
			return domain.Subscription{}, err
		}
	}
	return created, nil
}

func (m *memStore) Get(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	s, ok := m.subs[id]
	if !ok || s.TenantID != tenantID {
		return domain.Subscription{}, errs.ErrNotFound
	}
	return s, nil
}

// ClearBillingFailure mirrors the store's contract on the in-memory row: a
// sub with no record is InvalidState(billing_not_failing) and inTx is not run.
func (m *memStore) ClearBillingFailure(_ context.Context, tenantID, id string, inTx func(tx *sql.Tx, cleared domain.BillingFailure) error) (domain.BillingFailure, error) {
	s, ok := m.subs[id]
	if !ok || s.TenantID != tenantID {
		return domain.BillingFailure{}, errs.ErrNotFound
	}
	if s.BillingFailure == nil {
		return domain.BillingFailure{}, errs.InvalidState("billing is not failing on this subscription; there is nothing to retry").WithCode("billing_not_failing")
	}
	cleared := *s.BillingFailure
	if inTx != nil {
		if err := inTx(nil, cleared); err != nil {
			return domain.BillingFailure{}, err
		}
	}
	s.BillingFailure = nil
	m.subs[id] = s
	return cleared, nil
}

func (m *memStore) List(ctx context.Context, filter ListFilter) ([]domain.Subscription, int, error) {
	var result []domain.Subscription
	for _, s := range m.subs {
		if s.TenantID != filter.TenantID {
			continue
		}
		if filter.Status != "" && string(s.Status) != filter.Status {
			continue
		}
		result = append(result, s)
	}
	return result, len(result), nil
}

func (m *memStore) Update(ctx context.Context, tenantID string, s domain.Subscription) (domain.Subscription, error) {
	cur, ok := m.subs[s.ID]
	if !ok || cur.TenantID != tenantID {
		return domain.Subscription{}, errs.ErrNotFound
	}
	s.UpdatedAt = clock.Now(ctx)
	m.subs[s.ID] = s
	return s, nil
}

// ClosePeriodTx mirrors the store's ADR-115 CAS exactly: the row must still
// match `expected` (status, period start, next_billing_at) or nothing changes.
func (m *memStore) ClosePeriodTx(_ context.Context, _ *sql.Tx, tenantID, id string, expected PeriodSnapshot, periodStart, periodEnd, nextBillingAt time.Time) error {
	s, ok := m.subs[id]
	if !ok || s.TenantID != tenantID {
		return errs.ErrNotFound
	}
	if !snapshotMatches(s, expected) {
		return ErrPeriodMoved
	}
	s.CurrentBillingPeriodStart = &periodStart
	s.CurrentBillingPeriodEnd = &periodEnd
	s.NextBillingAt = &nextBillingAt
	m.subs[id] = s
	return nil
}

func snapshotMatches(s domain.Subscription, expected PeriodSnapshot) bool {
	sameTime := func(a, b *time.Time) bool {
		if a == nil || b == nil {
			return a == nil && b == nil
		}
		return a.Equal(*b)
	}
	return s.Status == expected.Status && sameTime(s.CurrentBillingPeriodStart, expected.Start) && sameTime(s.NextBillingAt, expected.Next)
}

// cancelAtomic mirrors the store's compare-and-set: a canceled row is
// already terminated, and any other row must still hold expected.
func (m *memStore) cancelAtomic(tenantID, id string, expected PeriodSnapshot, at time.Time) (domain.Subscription, error) {
	s, ok := m.subs[id]
	if !ok || s.TenantID != tenantID {
		return domain.Subscription{}, errs.ErrNotFound
	}
	if s.Status == domain.SubscriptionCanceled {
		return domain.Subscription{}, errs.InvalidState(fmt.Sprintf("cannot cancel %s subscription (already terminated)", s.Status))
	}
	if !snapshotMatches(s, expected) {
		return domain.Subscription{}, ErrPeriodMoved
	}
	s.Status = domain.SubscriptionCanceled
	s.CanceledAt = &at
	s.UpdatedAt = at
	m.subs[id] = s
	return s, nil
}

// The memory store keeps no billing intervals: both reads find none, so a
// cancel's interval check always passes here.
func (m *memStore) ListPlanIntervals(context.Context, string, string) ([]domain.PlanInterval, error) {
	return nil, nil
}

func (m *memStore) ListPlanIntervalsTx(context.Context, *sql.Tx, string) ([]domain.PlanInterval, error) {
	return nil, nil
}

// retireLiveOnlyState mirrors the store's retireLiveOnlyStateTx: the last
// write of every cancel writer clears the schedule and the pending plan
// change.
func (m *memStore) retireLiveOnlyState(id string) domain.Subscription {
	s := m.subs[id]
	s.CancelAtPeriodEnd = false
	s.PendingPlanID = ""
	s.PendingPlanEffectiveAt = nil
	m.subs[id] = s
	return s
}

func (m *memStore) CancelAtomicWithBill(_ context.Context, tenantID, id string, expected PeriodSnapshot, at time.Time, billFn func(tx *sql.Tx, canceled domain.Subscription) error) (domain.Subscription, error) {
	prev, existed := m.subs[id]
	canceled, err := m.cancelAtomic(tenantID, id, expected, at)
	if err != nil {
		return domain.Subscription{}, err
	}
	if billFn != nil {
		if err := billFn(nil, canceled); err != nil {
			// Simulate the tx rollback: restore the pre-cancel row.
			if existed {
				m.subs[id] = prev
			}
			return domain.Subscription{}, err
		}
	}
	return m.retireLiveOnlyState(id), nil
}

func (m *memStore) ScheduleCancellation(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	s, ok := m.subs[id]
	if !ok || s.TenantID != tenantID {
		return domain.Subscription{}, errs.ErrNotFound
	}
	// Mirror the store's status CAS.
	if s.Status != domain.SubscriptionActive {
		return domain.Subscription{}, errs.InvalidState(fmt.Sprintf(
			"This subscription just changed from %s to %s. Refresh the page and try again.",
			domain.SubscriptionActive, s.Status))
	}
	s.CancelAtPeriodEnd = true
	s.UpdatedAt = clock.Now(ctx)
	m.subs[id] = s
	return s, nil
}

func (m *memStore) ClearScheduledCancellation(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	s, ok := m.subs[id]
	if !ok || s.TenantID != tenantID {
		return domain.Subscription{}, errs.ErrNotFound
	}
	if !s.CancelAtPeriodEnd {
		return domain.Subscription{}, ErrNoScheduledCancel // mirrors the real store's CAS
	}
	s.CancelAtPeriodEnd = false
	s.UpdatedAt = clock.Now(ctx)
	m.subs[id] = s
	return s, nil
}

// LockForPlanChangeTx: the in-memory store has no locks or transactions, so
// it returns the subscription as Get does. The lock is proven against real
// Postgres in plan_change_race_integration_test.go.
func (m *memStore) LockForPlanChangeTx(ctx context.Context, _ *sql.Tx, tenantID, subscriptionID string) (domain.Subscription, error) {
	return m.Get(ctx, tenantID, subscriptionID)
}

// WithTenantTx: no transactions in memory; the *Tx methods ignore the tx.
// When fn fails, the rows it wrote are restored, as the real store's
// rollback does, so a test can see that a failed change left nothing behind.
func (m *memStore) WithTenantTx(_ context.Context, _ string, fn func(tx *sql.Tx) error) error {
	subs := maps.Clone(m.subs)
	if err := fn(nil); err != nil {
		m.subs = subs
		return err
	}
	return nil
}

// FindMeterConflicts: the in-memory fake reports no conflicts — the
// double-billing guard's SQL is proven against real Postgres in
// meter_overlap_guard_integration_test.go.
func (m *memStore) FindMeterConflicts(context.Context, string, string, string, string, []string) ([]MeterConflict, error) {
	return nil, nil
}

func (m *memStore) SetPendingPlanTx(ctx context.Context, _ *sql.Tx, tenantID, subscriptionID, pendingPlanID string, effectiveAt time.Time) (domain.Subscription, error) {
	s, ok := m.subs[subscriptionID]
	if !ok || s.TenantID != tenantID {
		return domain.Subscription{}, errs.ErrNotFound
	}
	s.PendingPlanID = pendingPlanID
	s.PendingPlanEffectiveAt = &effectiveAt
	s.UpdatedAt = clock.Now(ctx)
	m.subs[subscriptionID] = s
	return s, nil
}

func (m *memStore) ClearPendingPlan(ctx context.Context, tenantID, subscriptionID string) (domain.Subscription, error) {
	s, ok := m.subs[subscriptionID]
	if !ok || s.TenantID != tenantID {
		return domain.Subscription{}, errs.ErrNotFound
	}
	if s.PendingPlanID == "" {
		return domain.Subscription{}, ErrNoPendingChange
	}
	s.PendingPlanID = ""
	s.PendingPlanEffectiveAt = nil
	s.UpdatedAt = clock.Now(ctx)
	m.subs[subscriptionID] = s
	return s, nil
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestCreate(t *testing.T) {
	svc := NewService(newMemStore(), nil)
	ctx := context.Background()

	t.Run("starts now by default", func(t *testing.T) {
		sub, err := svc.Create(ctx, "t1", CreateInput{
			Code: "sub-002", DisplayName: "Active",
			CustomerID: "cus_1",
			PlanID:     "pln_1",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if sub.Status != domain.SubscriptionActive {
			t.Errorf("got status %q, want active", sub.Status)
		}
		if sub.StartedAt == nil {
			t.Error("started_at should be set")
		}
		if sub.BillingTime != domain.BillingTimeCalendar {
			t.Errorf("got billing_time %q, want calendar", sub.BillingTime)
		}
		if sub.PlanID != "pln_1" {
			t.Errorf("plan_id: got %q, want pln_1", sub.PlanID)
		}
	})

	t.Run("validation errors", func(t *testing.T) {
		cases := []CreateInput{
			{DisplayName: "x", CustomerID: "c", PlanID: "p"},                                   // missing code
			{Code: "x", CustomerID: "c", PlanID: "p"},                                          // missing display_name
			{Code: "x", DisplayName: "x", PlanID: "p"},                                         // missing customer_id
			{Code: "x", DisplayName: "x", CustomerID: "c"},                                     // missing plan_id
			{Code: "x", DisplayName: "x", CustomerID: "c", PlanID: "p", BillingTime: "weekly"}, // invalid billing_time
		}
		for _, input := range cases {
			_, err := svc.Create(ctx, "t1", input)
			if err == nil {
				t.Errorf("expected error for input %+v", input)
			}
		}
	})

	t.Run("ADR-031 biller called for active sub", func(t *testing.T) {
		svcWithBiller := NewService(newMemStore(), nil)
		fb := &fakeBiller{}
		svcWithBiller.SetBiller(fb)
		_, err := svcWithBiller.Create(ctx, "t1", CreateInput{
			Code: "sub-bill-active", DisplayName: "Active",
			CustomerID: "cus_1",
			PlanID:     "pln_1",
		})
		if err != nil {
			t.Fatalf("unexpected: %v", err)
		}
		// ADR-056: the day-1 invoice is now built in-tx via BillOnCreateTx.
		if fb.createTxCalls != 1 {
			t.Errorf("BillOnCreateTx called %d times, want 1", fb.createTxCalls)
		}
	})

	t.Run("PR-10: the final invoice is billed on Cancel (covers partial-period usage gap)", func(t *testing.T) {
		// Pre-fix: mid-period immediate cancel generated NO final
		// invoice. Customer's partial-period usage went uncaptured
		// (revenue leak). Fix: Service.Cancel now also calls
		// PlanCancelBill, which prices a usage + prorated
		// in_arrears base invoice for [period_start, canceled_at].
		svcWithBiller := NewService(newMemStore(), nil)
		fb := &fakeBiller{}
		svcWithBiller.SetBiller(fb)
		sub, err := svcWithBiller.Create(ctx, "t1", CreateInput{
			Code: "sub-cancel-mid", DisplayName: "Mid-period cancel",
			CustomerID: "cus_1",
			PlanID:     "pln_1",
		})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if _, err := svcWithBiller.Cancel(ctx, "t1", sub.ID); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		if fb.finalCalls != 1 {
			t.Errorf("final invoice billed %d times, want 1", fb.finalCalls)
		}
	})

	t.Run("ADR-056 a final-on-cancel billing failure rolls the cancel back (atomic)", func(t *testing.T) {
		// Pre-ADR-056 a final-on-cancel invoice failure was swallowed: the sub
		// was canceled with the partial period UNINVOICED — a revenue leak (no
		// final-on-cancel reconciler exists; the "G3 deferred reconciler" the old
		// comment referenced never did). Now the final invoice is built IN the
		// cancel tx, so a failure rolls the cancel back rather than orphaning an
		// uninvoiced canceled sub.
		store := newMemStore()
		svcWithBiller := NewService(store, nil)
		fb := &fakeBiller{finalCancelErr: fmt.Errorf("invoice insert failed")}
		svcWithBiller.SetBiller(fb)
		sub, err := svcWithBiller.Create(ctx, "t1", CreateInput{
			Code: "sub-cancel-final-err", DisplayName: "Final errpath",
			CustomerID: "cus_1",
			PlanID:     "pln_1",
		})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		finalizedBefore := fb.finalizeCalls
		if _, err := svcWithBiller.Cancel(ctx, "t1", sub.ID); err == nil {
			t.Fatal("a final-on-cancel billing failure must fail Cancel (atomic), not leave an uninvoiced canceled sub")
		}
		// The cancel must have rolled back — the sub is still active, not canceled.
		after, gerr := store.Get(ctx, "t1", sub.ID)
		if gerr != nil {
			t.Fatalf("get after rollback: %v", gerr)
		}
		if after.Status != domain.SubscriptionActive {
			t.Errorf("cancel must roll back on a final-invoice failure; status=%q, want active", after.Status)
		}
		// The collection after commit must NOT run when the cancel didn't commit.
		if fb.finalizeCalls != finalizedBefore {
			t.Errorf("FinalizeOnCreateInvoice ran %d time(s) after a rolled-back cancel, want 0", fb.finalizeCalls-finalizedBefore)
		}
	})

	t.Run("ADR-056 a write failure in the cancel tx fails the cancel and rolls it back", func(t *testing.T) {
		// The final invoice is written in the cancel tx, so a failure there is
		// the cancel's failure: nothing commits and nothing runs after commit;
		// the caller retries.
		store := newMemStore()
		svcWithBiller := NewService(store, nil)
		fb := &fakeBiller{}
		svcWithBiller.SetBiller(fb)
		sub, err := svcWithBiller.Create(ctx, "t1", CreateInput{
			Code: "sub-cancel-errpath", DisplayName: "Error on cancel",
			CustomerID: "cus_1",
			PlanID:     "pln_1",
		})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		fb.writeErr = fmt.Errorf("invoice insert failed")
		finalizedBefore := fb.finalizeCalls
		if _, err := svcWithBiller.Cancel(ctx, "t1", sub.ID); err == nil {
			t.Fatal("a write error in the cancel tx must fail the cancel")
		}
		after, gerr := store.Get(ctx, "t1", sub.ID)
		if gerr != nil {
			t.Fatalf("get after rollback: %v", gerr)
		}
		if after.Status != domain.SubscriptionActive {
			t.Errorf("status %q after a failed write, want active (rolled back)", after.Status)
		}
		if fb.finalizeCalls != finalizedBefore || fb.afterCommitCalls != 0 {
			t.Errorf("after a rolled-back cancel: collection ran %d time(s), unpriced count %d time(s); want 0 and 0 (#981)",
				fb.finalizeCalls-finalizedBefore, fb.afterCommitCalls)
		}
	})

	t.Run("ADR-056 a hard day-1 billing failure rolls back the create (atomic)", func(t *testing.T) {
		// Pre-ADR-056 a BillOnCreate failure was swallowed: the sub stayed
		// active with NO first-period invoice — a permanent revenue leak (the
		// cycle scheduler bills the UPCOMING period and skips the just-elapsed
		// in_advance segment, so it is NOT "deferred to next cycle close"). Now
		// the day-1 invoice is built IN the create tx, so a hard failure rolls
		// the whole create back rather than orphaning a sub.
		store := newMemStore()
		svcWithBiller := NewService(store, nil)
		fb := &fakeBiller{createTxErr: fmt.Errorf("invoice insert failed")}
		svcWithBiller.SetBiller(fb)
		_, err := svcWithBiller.Create(ctx, "t1", CreateInput{
			Code: "sub-bill-err", DisplayName: "Error path",
			CustomerID: "cus_1",
			PlanID:     "pln_1",
		})
		if err == nil {
			t.Fatal("a day-1 billing failure must fail Create (atomic), not orphan a sub with no first-period invoice")
		}
		if len(store.subs) != 0 {
			t.Fatalf("subscription must be rolled back on a billing failure; got %d persisted", len(store.subs))
		}
		if fb.createTxCalls != 1 {
			t.Errorf("BillOnCreateTx called %d times, want 1", fb.createTxCalls)
		}
		if fb.finalizeCalls != 0 {
			t.Errorf("FinalizeOnCreateInvoice must NOT run when the create rolled back; got %d", fb.finalizeCalls)
		}
	})
}

// After a cancel commits, its final invoice is collected
// (FinalizeOnCreateInvoice), and the caller's context ending right after the
// commit does not stop that: the API request's timeout or a client disconnect
// for Cancel, the dunning tick stopping for dunning's cancel.
//
// Mutation: collect on the caller's ctx → the leg sees context.Canceled.
func TestCancel_CollectsTheFinalInvoiceAfterCommit_EvenIfTheCallerStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := NewService(newMemStore(), nil)
	fb := &fakeBiller{}
	svc.SetBiller(fb)
	id := seedActiveSub(t, svc, fb)
	fb.finalCancelInv = domain.Invoice{ID: "inv_final", Currency: "USD"}
	fb.onAfterCommit = cancel // the request ends as the cancel commits

	if _, err := svc.Cancel(ctx, "t1", id); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if !slices.Equal(fb.postCommit, []string{"finalize:inv_final"}) || !slices.Equal(fb.postCommitCtxErr, []error{nil}) {
		t.Errorf("post-commit legs %v saw ctx.Err() = %v, want [finalize:inv_final] with no error: the final invoice must be collected whatever the caller does", fb.postCommit, fb.postCommitCtxErr)
	}
}

// fakeBiller captures the billing calls a subscription change makes, for the
// ADR-031 / ADR-056 tests.
type fakeBiller struct {
	finalCalls     int
	finalCancelErr error
	finalCancelInv domain.Invoice
	createTxCalls  int
	finalizedAt    []time.Time // the instant each FinalizeOnCreateInvoice ran on
	createTxOK     bool
	createTxInv    domain.Invoice
	createTxErr    error
	finalizeCalls  int
	// The cancel's writer (PlanCancelBill's): how often it ran in the cancel
	// tx, and the error it fails with.
	writeCalls int
	writeErr   error
	// planAts is the instant of each PlanCancelBill call and plannedFrom the
	// row it priced; writeMoved is how many writer calls answer
	// ErrPeriodMoved first. onPlan, when set, runs inside each
	// PlanCancelBill call, as a change that commits while the cancel is
	// priced.
	planAts     []time.Time
	plannedFrom []domain.Subscription
	writeMoved  int
	onPlan      func()
	// afterCommitCalls counts runs of the cancel writer's
	// afterCommit (the unpriced-usage count, #981): post-commit only.
	afterCommitCalls int
	// postCommit is the post-commit legs in order: "finalize:<invoice id>"
	// per FinalizeOnCreateInvoice.
	postCommit []string
	// onAfterCommit runs inside the cancel writer's afterCommit,
	// right after the cancel commits; a test ends the caller's context here.
	onAfterCommit func()
	// postCommitCtxErr is ctx.Err() as each post-commit leg saw it, in
	// postCommit's order.
	postCommitCtxErr []error
}

// PlanCancelBill counts the plan in finalCalls, records its instant in
// planAts and its row in plannedFrom, and runs onPlan; it fails with
// finalCancelErr. Its writer counts its writes in writeCalls and fails with
// writeErr. While writeMoved is above zero, the writer answers
// ErrPeriodMoved instead, once per call, as a change that committed while
// the cancel was priced would.
func (f *fakeBiller) PlanCancelBill(_ context.Context, sub domain.Subscription, at time.Time) (BillWriter, error) {
	f.finalCalls++
	f.planAts = append(f.planAts, at)
	f.plannedFrom = append(f.plannedFrom, sub)
	if f.onPlan != nil {
		f.onPlan()
	}
	if f.finalCancelErr != nil {
		return nil, f.finalCancelErr
	}
	return func(context.Context, *sql.Tx, domain.Subscription) (domain.Invoice, func(), error) {
		if f.writeMoved > 0 {
			f.writeMoved--
			return domain.Invoice{}, nil, ErrPeriodMoved
		}
		f.writeCalls++
		if f.writeErr != nil {
			return domain.Invoice{}, nil, f.writeErr
		}
		afterCommit := func() {
			f.afterCommitCalls++
			if f.onAfterCommit != nil {
				f.onAfterCommit()
			}
		}
		return f.finalCancelInv, afterCommit, nil
	}, nil
}

func (f *fakeBiller) BillOnCreateTx(_ context.Context, _ *sql.Tx, _ domain.Subscription) (domain.Invoice, bool, error) {
	f.createTxCalls++
	return f.createTxInv, f.createTxOK, f.createTxErr
}

func (f *fakeBiller) FinalizeOnCreateInvoice(ctx context.Context, _ domain.Subscription, inv domain.Invoice) {
	f.finalizeCalls++
	f.finalizedAt = append(f.finalizedAt, clock.Now(ctx))
	f.postCommit = append(f.postCommit, "finalize:"+inv.ID)
	f.postCommitCtxErr = append(f.postCommitCtxErr, ctx.Err())
}

// fakePlanReader returns plans by id — lets tests stub plan intervals
// for the yearly-vs-monthly period-anchoring branches without standing
// up the full pricing package.
type fakePlanReader struct {
	plans map[string]domain.Plan
}

func (f *fakePlanReader) GetPlan(_ context.Context, _, planID string) (domain.Plan, error) {
	if p, ok := f.plans[planID]; ok {
		return p, nil
	}
	return domain.Plan{}, fmt.Errorf("no stub for plan %s", planID)
}

// fakeSettings is a SettingsReader that returns a fixed timezone — used
// to assert the day-grade snap honours the tenant's configured TZ.
type fakeSettings struct{ tz string }

func (f fakeSettings) Get(_ context.Context, _ string) (domain.TenantSettings, error) {
	return domain.TenantSettings{Timezone: f.tz}, nil
}

// TestPeriod_DayGradeSnap pins the day-grade calendar billing
// behaviour: a subscription created at any wall-clock time on a given
// day produces a period whose start is 00:00 in tenant TZ, NOT the
// raw timestamp. Without this, a 14:00 signup gets billed for 30/31
// days (truncating int division) even though the UI shows the period
// as a whole month — Chargebee / Lago default. ADR follow-up.
func TestPeriod_DayGradeSnap(t *testing.T) {
	ctx := context.Background()

	// Asia/Kolkata: UTC+05:30, no DST. Picked because the screenshot
	// that surfaced this bug used IST and because no-DST keeps the
	// expected values trivially predictable.
	ist, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatalf("load Asia/Kolkata: %v", err)
	}
	// Fix the clock at May 1, 2026 14:00 IST. Pre-snap, periodStart
	// would be this exact instant; post-snap it should be May 1 00:00
	// IST.
	creation := time.Date(2026, 5, 1, 14, 0, 0, 0, ist)
	expectedStart := time.Date(2026, 5, 1, 0, 0, 0, 0, ist).UTC()
	expectedEnd := time.Date(2026, 6, 1, 0, 0, 0, 0, ist).UTC()

	svc := NewService(newMemStore(), clock.NewFake(creation))
	svc.SetSettingsReader(fakeSettings{tz: "Asia/Kolkata"})

	sub, err := svc.Create(ctx, "t1", CreateInput{
		Code: "sub-snap-calendar", DisplayName: "Snap Calendar",
		CustomerID: "cus_1",
		PlanID:     "pln_1",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sub.CurrentBillingPeriodStart == nil || !sub.CurrentBillingPeriodStart.Equal(expectedStart) {
		t.Errorf("calendar periodStart: got %v, want %v", sub.CurrentBillingPeriodStart, expectedStart)
	}
	if sub.CurrentBillingPeriodEnd == nil || !sub.CurrentBillingPeriodEnd.Equal(expectedEnd) {
		t.Errorf("calendar periodEnd: got %v, want %v", sub.CurrentBillingPeriodEnd, expectedEnd)
	}

	// Anniversary billing: same snap rule — 14:00 signup → 00:00
	// start in tenant TZ. For a May 1 IST start the next anniversary is
	// June 1 IST (May has 31 days), identical to the calendar boundary —
	// computed in the TENANT zone (ADR-058), NOT a UTC AddDate on the
	// UTC-located start (which lands a day early on May 31 IST).
	sub, err = svc.Create(ctx, "t1", CreateInput{
		Code: "sub-snap-anniversary", DisplayName: "Snap Anniversary",
		CustomerID:  "cus_1",
		PlanID:      "pln_1",
		BillingTime: domain.BillingTimeAnniversary,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sub.CurrentBillingPeriodStart == nil || !sub.CurrentBillingPeriodStart.Equal(expectedStart) {
		t.Errorf("anniversary periodStart: got %v, want %v", sub.CurrentBillingPeriodStart, expectedStart)
	}
	annivExpectedEnd := expectedEnd // June 1 IST — same as the calendar boundary for a 1st-of-month start
	if sub.CurrentBillingPeriodEnd == nil || !sub.CurrentBillingPeriodEnd.Equal(annivExpectedEnd) {
		t.Errorf("anniversary periodEnd: got %v, want %v", sub.CurrentBillingPeriodEnd, annivExpectedEnd)
	}

	// SettingsReader nil → UTC fallback, behaviour stays correct.
	// Operators who haven't configured a TZ get the same shape, just
	// against the UTC clock instead.
	svcUTC := NewService(newMemStore(), clock.NewFake(creation))
	subUTC, err := svcUTC.Create(ctx, "t1", CreateInput{
		Code: "sub-snap-utc", DisplayName: "Snap UTC",
		CustomerID: "cus_1",
		PlanID:     "pln_1",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// 14:00 IST = 08:30 UTC, so the UTC start-of-day is May 1 00:00
	// UTC = April 30 18:30 IST. The snap targets UTC midnight here.
	expectedUTCStart := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	if !subUTC.CurrentBillingPeriodStart.Equal(expectedUTCStart) {
		t.Errorf("UTC fallback periodStart: got %v, want %v", subUTC.CurrentBillingPeriodStart, expectedUTCStart)
	}
}

func TestCancel_ActiveThenCanceled(t *testing.T) {
	svc := NewService(newMemStore(), nil)
	ctx := context.Background()

	sub, _ := svc.Create(ctx, "t1", CreateInput{
		Code: "sub-act", DisplayName: "Test", CustomerID: "c",
		PlanID: "p",
	})

	t.Run("cancel active", func(t *testing.T) {
		canceled, err := svc.Cancel(ctx, "t1", sub.ID)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if canceled.Status != domain.SubscriptionCanceled {
			t.Errorf("got status %q, want canceled", canceled.Status)
		}
	})

	t.Run("cannot cancel canceled", func(t *testing.T) {
		_, err := svc.Cancel(ctx, "t1", sub.ID)
		if err == nil {
			t.Fatal("expected error canceling already canceled")
		}
	})
}

// TestSchedulePlanChange locks in that a plan change records the pending
// fields at the billing period boundary and leaves plan_id untouched.
// Cancel-pending, a later schedule replacing the pending one and a body with
// no plan are exercised too.
func TestSchedulePlanChange(t *testing.T) {
	svc := NewService(newMemStore(), nil)
	ctx := context.Background()

	sub, _ := svc.Create(ctx, "t1", CreateInput{
		Code: "sub-sched", DisplayName: "Test", CustomerID: "c",
		PlanID: "plan_old",
	})

	store := svc.store.(*memStore)
	s := store.subs[sub.ID]
	start := clock.Now(ctx).AddDate(0, 0, -5)
	end := clock.Now(ctx).AddDate(0, 0, 25)
	s.CurrentBillingPeriodStart = &start
	s.CurrentBillingPeriodEnd = &end
	store.subs[sub.ID] = s

	t.Run("records pending, leaves plan_id untouched", func(t *testing.T) {
		result, err := svc.SchedulePlanChange(ctx, "t1", sub.ID, PlanChangeInput{PlanID: "plan_new"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result.PlanID != "plan_old" {
			t.Errorf("plan_id must not change on scheduled: got %q, want plan_old", result.PlanID)
		}
		if result.PendingPlanID != "plan_new" {
			t.Errorf("pending_plan_id: got %q, want plan_new", result.PendingPlanID)
		}
		if result.PendingPlanEffectiveAt == nil {
			t.Fatal("pending_plan_effective_at must be set")
		}
		if !result.PendingPlanEffectiveAt.Equal(end) {
			t.Errorf("pending_plan_effective_at: got %v, want period end %v", *result.PendingPlanEffectiveAt, end)
		}
	})

	t.Run("cancel pending clears scheduled change", func(t *testing.T) {
		updated, canceled, err := svc.CancelPendingPlanChange(ctx, "t1", sub.ID)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !canceled {
			t.Error("canceled = false, want true: a change was scheduled")
		}
		if updated.PendingPlanID != "" {
			t.Errorf("pending_plan_id should be cleared: got %q", updated.PendingPlanID)
		}
		if updated.PendingPlanEffectiveAt != nil {
			t.Errorf("pending_plan_effective_at should be nil: got %v", updated.PendingPlanEffectiveAt)
		}
		if updated.PlanID != "plan_old" {
			t.Errorf("plan_id should remain unchanged: got %q", updated.PlanID)
		}
	})

	t.Run("cancel with no pending is no-op", func(t *testing.T) {
		updated, canceled, err := svc.CancelPendingPlanChange(ctx, "t1", sub.ID)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if canceled {
			t.Error("canceled = true, want false: nothing was scheduled")
		}
		if updated.PendingPlanID != "" {
			t.Errorf("expected no pending: got %q", updated.PendingPlanID)
		}
	})

	t.Run("a later schedule replaces the pending one", func(t *testing.T) {
		if _, err := svc.SchedulePlanChange(ctx, "t1", sub.ID, PlanChangeInput{PlanID: "plan_first"}); err != nil {
			t.Fatalf("schedule: %v", err)
		}
		result, err := svc.SchedulePlanChange(ctx, "t1", sub.ID, PlanChangeInput{PlanID: "plan_second"})
		if err != nil {
			t.Fatalf("schedule again: %v", err)
		}
		if result.PlanID != "plan_old" || result.PendingPlanID != "plan_second" {
			t.Errorf("subscription = plan %q pending %q, want plan_old with plan_second pending", result.PlanID, result.PendingPlanID)
		}
	})

	t.Run("no plan is refused naming plan_id", func(t *testing.T) {
		_, err := svc.SchedulePlanChange(ctx, "t1", sub.ID, PlanChangeInput{})
		if !errors.Is(err, errs.ErrValidation) || errs.Field(err) != "plan_id" {
			t.Errorf("err = %v, want a validation error on plan_id", err)
		}
	})
}

// TestScheduleCancel covers the service layer of the scheduled cancel: it
// sets the at-period-end flag, a canceled subscription is refused before
// anything is written, and the clear undoes the schedule.
func TestScheduleCancel(t *testing.T) {
	now := time.Date(2026, 4, 25, 12, 0, 0, 0, time.UTC)
	periodStart := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)

	mkSvc := func() (*Service, domain.Subscription) {
		svc := NewService(newMemStore(), clock.NewFake(now))
		sub, _ := svc.Create(context.Background(), "t1", CreateInput{
			Code: "sub-sched", DisplayName: "Test", CustomerID: "c",
			PlanID: "p",
		})
		stored, _ := svc.Get(context.Background(), "t1", sub.ID)
		stored.CurrentBillingPeriodStart = &periodStart
		stored.CurrentBillingPeriodEnd = &periodEnd
		_, _ = svc.store.(*memStore).Update(context.Background(), "t1", stored)
		return svc, stored
	}

	t.Run("at_period_end sets the flag", func(t *testing.T) {
		svc, sub := mkSvc()
		out, err := svc.ScheduleCancel(context.Background(), "t1", sub.ID)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !out.CancelAtPeriodEnd {
			t.Error("cancel_at_period_end should be true")
		}
	})

	t.Run("refuses a canceled subscription", func(t *testing.T) {
		svc, sub := mkSvc()
		store := svc.store.(*memStore)
		canceled := store.subs[sub.ID]
		canceled.Status = domain.SubscriptionCanceled
		canceled.CanceledAt = &now
		store.subs[sub.ID] = canceled
		_, err := svc.ScheduleCancel(context.Background(), "t1", sub.ID)
		if !errors.Is(err, errs.ErrInvalidState) {
			t.Fatalf("err = %v, want invalid state", err)
		}
		// The service's own sentence: the store's refusal says the status
		// "just changed", which is false of a subscription canceled long ago.
		if want := "A canceled subscription can't be scheduled to cancel."; !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, want it to say %q", err, want)
		}
		if store.subs[sub.ID].CancelAtPeriodEnd {
			t.Error("the refused schedule set cancel_at_period_end")
		}
	})

	t.Run("clear undoes any prior schedule", func(t *testing.T) {
		svc, sub := mkSvc()
		_, err := svc.ScheduleCancel(context.Background(), "t1", sub.ID)
		if err != nil {
			t.Fatalf("schedule: %v", err)
		}
		out, cleared, err := svc.ClearScheduledCancel(context.Background(), "t1", sub.ID)
		if err != nil {
			t.Fatalf("clear: %v", err)
		}
		if !cleared {
			t.Error("cleared = false, want true: a schedule was removed")
		}
		if out.CancelAtPeriodEnd {
			t.Error("cancel_at_period_end should be false after clear")
		}
	})
}

// TestPeriodAnchoring: a created subscription's first billing period starts
// on the create day. Calendar billing gives a stub period that ends at the
// next calendar month; anniversary gives a full cycle from the create day.
func TestPeriodAnchoring(t *testing.T) {
	// Pick a mid-month "now" so the calendar-billing branch produces a
	// non-trivial stub. UTC for all snaps — no tenant TZ surprises.
	now := time.Date(2025, 11, 29, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()

	t.Run("Create + calendar on a month boundary → full cycle, no stub", func(t *testing.T) {
		// Created on Dec 1: the period starts on a calendar boundary, so
		// it is a full cycle Dec 1 → Jan 1, not an empty stub.
		onBoundary := time.Date(2025, 12, 1, 9, 0, 0, 0, time.UTC)
		svc := NewService(newMemStore(), clock.NewFake(onBoundary))
		sub, err := svc.Create(ctx, "t1", CreateInput{
			Code: "s", DisplayName: "n", CustomerID: "c",
			PlanID:      "p",
			BillingTime: domain.BillingTimeCalendar,
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		wantPeriodStart := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)
		wantPeriodEnd := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if !sub.CurrentBillingPeriodStart.Equal(wantPeriodStart) {
			t.Errorf("period_start: got %v, want %v", sub.CurrentBillingPeriodStart, wantPeriodStart)
		}
		if !sub.CurrentBillingPeriodEnd.Equal(wantPeriodEnd) {
			t.Errorf("period_end: got %v, want %v (full cycle, no stub)", sub.CurrentBillingPeriodEnd, wantPeriodEnd)
		}
	})

	t.Run("Create + calendar → period starts on the create day, NOT month start", func(t *testing.T) {
		svc := NewService(newMemStore(), clock.NewFake(now))
		sub, err := svc.Create(ctx, "t1", CreateInput{
			Code: "s", DisplayName: "n", CustomerID: "c",
			PlanID:      "p",
			BillingTime: domain.BillingTimeCalendar,
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		// period_start = the create instant snapped to its day (Nov 29
		// 00:00), NOT the start of the month (Nov 1): the customer is not
		// billed for days before the subscription existed.
		wantPeriodStart := time.Date(2025, 11, 29, 0, 0, 0, 0, time.UTC)
		wantPeriodEnd := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)
		if !sub.CurrentBillingPeriodStart.Equal(wantPeriodStart) {
			t.Errorf("period_start: got %v, want %v (NOT backdated to Nov 1)", sub.CurrentBillingPeriodStart, wantPeriodStart)
		}
		if !sub.CurrentBillingPeriodEnd.Equal(wantPeriodEnd) {
			t.Errorf("period_end: got %v, want %v", sub.CurrentBillingPeriodEnd, wantPeriodEnd)
		}
	})

	t.Run("Create + anniversary → period starts on the create day, ends +1 month", func(t *testing.T) {
		svc := NewService(newMemStore(), clock.NewFake(now))
		sub, err := svc.Create(ctx, "t1", CreateInput{
			Code: "s", DisplayName: "n", CustomerID: "c",
			PlanID:      "p",
			BillingTime: domain.BillingTimeAnniversary,
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		wantPeriodStart := time.Date(2025, 11, 29, 0, 0, 0, 0, time.UTC)
		wantPeriodEnd := time.Date(2025, 12, 29, 0, 0, 0, 0, time.UTC)
		if !sub.CurrentBillingPeriodStart.Equal(wantPeriodStart) {
			t.Errorf("period_start: got %v, want %v", sub.CurrentBillingPeriodStart, wantPeriodStart)
		}
		if !sub.CurrentBillingPeriodEnd.Equal(wantPeriodEnd) {
			t.Errorf("period_end: got %v, want %v (anniversary cycle, NOT calendar)", sub.CurrentBillingPeriodEnd, wantPeriodEnd)
		}
	})

	t.Run("Create + anniversary + yearly plan → first period is 1 YEAR, not 1 month (Bug #10)", func(t *testing.T) {
		// The period helpers read the plan's interval. With monthly math a
		// yearly plan's first cycle would bill 1/12 of the yearly fee.
		svc := NewService(newMemStore(), clock.NewFake(now))
		svc.SetPlanReader(&fakePlanReader{plans: map[string]domain.Plan{
			"p": {ID: "p", BillingInterval: domain.BillingYearly},
		}})
		sub, err := svc.Create(ctx, "t1", CreateInput{
			Code: "s", DisplayName: "n", CustomerID: "c",
			PlanID:      "p",
			BillingTime: domain.BillingTimeAnniversary,
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		wantPeriodStart := time.Date(2025, 11, 29, 0, 0, 0, 0, time.UTC)
		wantPeriodEnd := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC) // +1 YEAR
		if !sub.CurrentBillingPeriodStart.Equal(wantPeriodStart) {
			t.Errorf("period_start: got %v, want %v", sub.CurrentBillingPeriodStart, wantPeriodStart)
		}
		if !sub.CurrentBillingPeriodEnd.Equal(wantPeriodEnd) {
			t.Errorf("period_end: got %v, want %v (full year, NOT 1 month)", sub.CurrentBillingPeriodEnd, wantPeriodEnd)
		}
	})

	t.Run("SchedulePlanChange allows a plan change to another billing interval", func(t *testing.T) {
		// The close that applies the change starts the next period on the
		// new plan's interval, so monthly → yearly is a plain change.
		svc := NewService(newMemStore(), clock.NewFake(now))
		svc.SetPlanReader(&fakePlanReader{plans: map[string]domain.Plan{
			"p_monthly": {ID: "p_monthly", BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInArrears},
			"p_yearly":  {ID: "p_yearly", BillingInterval: domain.BillingYearly, BaseBillTiming: domain.BillInArrears},
		}})
		sub, err := svc.Create(ctx, "t1", CreateInput{
			Code: "s", DisplayName: "n", CustomerID: "c",
			PlanID: "p_monthly",
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if _, err := svc.SchedulePlanChange(ctx, "t1", sub.ID, PlanChangeInput{PlanID: "p_yearly"}); err != nil {
			t.Errorf("monthly → yearly change should succeed, got: %v", err)
		}
	})

	t.Run("SchedulePlanChange rejects a plan change that changes bill_timing", func(t *testing.T) {
		// User's exact scenario: active sub on Plan A
		// (in_arrears $29/mo). Schedule a swap to Plan B
		// (in_advance $49/mo). The cross-bill-timing boundary swap
		// path is not exercised end-to-end, so reject at request
		// time and steer the operator to cancel + recreate.
		svc := NewService(newMemStore(), clock.NewFake(now))
		svc.SetPlanReader(&fakePlanReader{plans: map[string]domain.Plan{
			"p_arrears": {ID: "p_arrears", BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInArrears},
			"p_advance": {ID: "p_advance", BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInAdvance},
		}})
		sub, err := svc.Create(ctx, "t1", CreateInput{
			Code: "s", DisplayName: "n", CustomerID: "c",
			PlanID: "p_arrears",
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		_, err = svc.SchedulePlanChange(ctx, "t1", sub.ID, PlanChangeInput{PlanID: "p_advance"})
		if err == nil {
			t.Error("expected error on scheduled plan-swap that changes bill_timing")
		}
	})

	t.Run("SchedulePlanChange allows a plan change when bill_timing matches", func(t *testing.T) {
		// Same-timing swap (in_arrears $29 → in_arrears $49) is the
		// vanilla supported path. Must not regress.
		svc := NewService(newMemStore(), clock.NewFake(now))
		svc.SetPlanReader(&fakePlanReader{plans: map[string]domain.Plan{
			"p_arrears_a": {ID: "p_arrears_a", BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInArrears},
			"p_arrears_b": {ID: "p_arrears_b", BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInArrears},
		}})
		sub, err := svc.Create(ctx, "t1", CreateInput{
			Code: "s", DisplayName: "n", CustomerID: "c",
			PlanID: "p_arrears_a",
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		_, err = svc.SchedulePlanChange(ctx, "t1", sub.ID, PlanChangeInput{PlanID: "p_arrears_b"})
		if err != nil {
			t.Errorf("same-timing swap should succeed, got: %v", err)
		}
	})

	t.Run("Create (starts now) + yearly plan → first period is 1 year from now (no calendar stub)", func(t *testing.T) {
		// Yearly billing ignores billing_time — Stripe doesn't ship
		// calendar yearly either. Even with billing_time=calendar, a
		// yearly plan anchors anniversary-style.
		svc := NewService(newMemStore(), clock.NewFake(now))
		svc.SetPlanReader(&fakePlanReader{plans: map[string]domain.Plan{
			"p": {ID: "p", BillingInterval: domain.BillingYearly},
		}})
		sub, _ := svc.Create(ctx, "t1", CreateInput{
			Code: "s", DisplayName: "n", CustomerID: "c",
			PlanID:      "p",
			BillingTime: domain.BillingTimeCalendar, // intentionally calendar
		})
		wantPeriodStart := time.Date(2025, 11, 29, 0, 0, 0, 0, time.UTC)
		wantPeriodEnd := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC) // +1 YEAR (billing_time ignored)
		if !sub.CurrentBillingPeriodStart.Equal(wantPeriodStart) {
			t.Errorf("period_start: got %v, want %v", sub.CurrentBillingPeriodStart, wantPeriodStart)
		}
		if !sub.CurrentBillingPeriodEnd.Equal(wantPeriodEnd) {
			t.Errorf("period_end: got %v, want %v (yearly forces anniversary, ignores calendar)", sub.CurrentBillingPeriodEnd, wantPeriodEnd)
		}
	})
}

// TestCreate_WithNoInstantStampsWallClock: with no instant bound, Create
// stamps wall-clock time.
func TestCreate_WithNoInstantStampsWallClock(t *testing.T) {
	store := newMemStore()
	svc := NewService(store, nil)

	before := time.Now().UTC()
	sub, err := svc.Create(context.Background(), "t1", CreateInput{
		Code:        "sub-fallback",
		DisplayName: "Fallback",
		CustomerID:  "cus_fallback",
		PlanID:      "pln_1",
	})
	after := time.Now().UTC()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sub.StartedAt == nil {
		t.Fatal("started_at should be set")
	}
	if sub.StartedAt.Before(before.Add(-1*time.Second)) || sub.StartedAt.After(after.Add(1*time.Second)) {
		t.Errorf("started_at: got %v, want between %v and %v (wall-clock fallback)",
			*sub.StartedAt, before, after)
	}
}

// TestSubMutators_StampTheDecidedTime enumerates every public Service
// mutator that touches a subscription row, and asserts each stamps its
// writes at the request's instant: the API binds it, and the
// mutator's writes (updated_at, canceled_at) read it. Failure means a
// mutator writes on a time of its own. Add a new mutator to the table below.
func TestSubMutators_StampTheDecidedTime(t *testing.T) {
	frozen := time.Date(2024, 4, 15, 12, 0, 0, 0, time.UTC)

	// decided is the request's time, as the API binds it.
	decided := clock.WithEffectiveNow(postgres.WithLivemode(context.Background(), false), frozen)
	newPinned := func(t *testing.T, status domain.SubscriptionStatus) (*Service, domain.Subscription) {
		t.Helper()
		store := newMemStore()
		svc := NewService(store, nil)
		// Seed a sub directly via the store so we sidestep Create's
		// own (correctly-bound) path — the goal is to exercise the
		// post-create mutators in isolation.
		sub, err := store.CreateWithBill(context.Background(), "t1", domain.Subscription{
			Code:        "sub-pinned",
			DisplayName: "Pinned",
			CustomerID:  "cus_pinned",
			Status:      status,
			PlanID:      "pln_1",
		}, nil)
		if err != nil {
			t.Fatalf("seed sub: %v", err)
		}
		return svc, sub
	}

	// Every contract case names the mutator, the precondition status,
	// and runs the action. The assertion is uniform: UpdatedAt (or
	// CanceledAt) on the returned domain object must equal frozen.
	t.Run("Cancel", func(t *testing.T) {
		svc, sub := newPinned(t, domain.SubscriptionActive)
		out, err := svc.Cancel(decided, "t1", sub.ID)
		if err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		if out.CanceledAt == nil || !out.CanceledAt.Equal(frozen) {
			t.Errorf("canceled_at: got %v, want %v (frozen)", out.CanceledAt, frozen)
		}
		if !out.UpdatedAt.Equal(frozen) {
			t.Errorf("updated_at: got %v, want %v (frozen)", out.UpdatedAt, frozen)
		}
	})

	t.Run("SchedulePlanChange", func(t *testing.T) {
		svc, sub := newPinned(t, domain.SubscriptionActive)
		res, err := svc.SchedulePlanChange(decided, "t1", sub.ID, PlanChangeInput{PlanID: "pln_2"})
		if err != nil {
			t.Fatalf("SchedulePlanChange: %v", err)
		}
		if !res.UpdatedAt.Equal(frozen) {
			t.Errorf("updated_at: got %v, want %v (frozen)", res.UpdatedAt, frozen)
		}
	})

	t.Run("CancelPendingPlanChange", func(t *testing.T) {
		svc, sub := newPinned(t, domain.SubscriptionActive)
		// Schedule a plan change so there's something to cancel.
		_, err := svc.store.SetPendingPlanTx(context.Background(), nil, "t1", sub.ID, "pln_2", frozen.Add(72*time.Hour))
		if err != nil {
			t.Fatalf("seed pending plan: %v", err)
		}
		out, _, err := svc.CancelPendingPlanChange(decided, "t1", sub.ID)
		if err != nil {
			t.Fatalf("CancelPendingPlanChange: %v", err)
		}
		if !out.UpdatedAt.Equal(frozen) {
			t.Errorf("updated_at: got %v, want %v (frozen)", out.UpdatedAt, frozen)
		}
	})
}

// CustomerSubPlanCurrencies (ADR-100 pin) — the fake has no plan table, so
// it reports no cross-sub currencies; the pin's cross-sub clause is covered
// by the real-Postgres integration tests.
func (m *memStore) CustomerSubPlanCurrencies(_ context.Context, _, _, _ string) ([]SubPlanCurrency, error) {
	return nil, nil
}
