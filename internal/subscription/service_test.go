package subscription

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/run"
)

// memStore is an in-memory Store implementation used across the subscription
// package's unit tests. It does not enforce every invariant the postgres store
// does — it covers just the behaviour the service layer depends on (atomic
// transitions).
type memStore struct {
	subs map[string]domain.Subscription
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

// CreateOnPlanTx is a move's create: it stores the record with its own id as
// its code, as the real store does for a record made through the plan routes.
func (m *memStore) CreateOnPlanTx(ctx context.Context, _ *sql.Tx, tenantID string, s domain.Subscription) (domain.Subscription, bool, error) {
	s.Code = fmt.Sprintf("hc_sub_%d", len(m.subs)+1)
	created, err := m.create(ctx, tenantID, s)
	return created, err == nil, err
}

// WithCustomerRulesLock runs fn for an active customer, and puts the records
// back as they were when fn fails: the rollback of the real transaction.
func (m *memStore) WithCustomerRulesLock(_ context.Context, _, _ string, fn func(*sql.Tx, domain.CustomerStatus) error) error {
	before := maps.Clone(m.subs)
	if err := fn(nil, domain.CustomerStatusActive); err != nil {
		m.subs = before
		return err
	}
	return nil
}

func (m *memStore) ActiveByCustomer(_ context.Context, tenantID, customerID string) (domain.Subscription, bool, error) {
	return m.active(tenantID, customerID)
}

func (m *memStore) ActiveByCustomerTx(_ context.Context, _ *sql.Tx, customerID string) (domain.Subscription, bool, error) {
	return m.active("", customerID)
}

// active is the customer's active record; any tenant when tenantID is "".
func (m *memStore) active(tenantID, customerID string) (domain.Subscription, bool, error) {
	for _, s := range m.subs {
		if s.CustomerID == customerID && s.Status == domain.SubscriptionActive && (tenantID == "" || s.TenantID == tenantID) {
			return s, true, nil
		}
	}
	return domain.Subscription{}, false, nil
}

// CancelTx mirrors the store's compare-and-set: a canceled row is already
// terminated, and any other row must still hold expected. billFn runs after
// the flip; the lock's rollback undoes both when it fails.
func (m *memStore) CancelTx(_ context.Context, tx *sql.Tx, id string, expected PeriodSnapshot, at time.Time, billFn func(*sql.Tx, domain.Subscription) error) (domain.Subscription, error) {
	s, ok := m.subs[id]
	if !ok {
		return domain.Subscription{}, errs.ErrNotFound
	}
	if s.Status == domain.SubscriptionCanceled {
		return domain.Subscription{}, errAlreadyTerminated(s.Status)
	}
	if !snapshotMatches(s, expected) {
		return domain.Subscription{}, ErrPeriodMoved
	}
	s.Status = domain.SubscriptionCanceled
	s.CanceledAt = &at
	s.UpdatedAt = at
	m.subs[id] = s
	if billFn != nil {
		if err := billFn(tx, s); err != nil {
			return domain.Subscription{}, err
		}
	}
	return s, nil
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

// The memory store keeps no billing intervals: both reads find none, so a
// cancel's interval check always passes here.
func (m *memStore) ListPlanIntervals(context.Context, string, string) ([]domain.PlanInterval, error) {
	return nil, nil
}

func (m *memStore) ListPlanIntervalsTx(context.Context, *sql.Tx, string) ([]domain.PlanInterval, error) {
	return nil, nil
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// newPlanSvc is a service over store whose readers know the customer cus_1
// and the plan pln_1, for the unit tests of a plan's end and move.
func newPlanSvc(store *memStore, clk clock.Clock) *Service {
	svc := NewService(store, clk)
	svc.SetCustomerReader(&fakeCustomerReader{cust: domain.Customer{ID: "cus_1", Status: domain.CustomerStatusActive}})
	svc.SetPlanReader(&fakePlanReader{plans: map[string]domain.Plan{
		"pln_1": {ID: "pln_1", Currency: "USD", Status: domain.PlanActive},
	}})
	return svc
}

// seedActiveSub puts an active record of cus_1 on pln_1 in svc's store, in
// the first period a move now would give it, and returns its id.
func seedActiveSub(t *testing.T, svc *Service) string {
	t.Helper()
	now := svc.clock.Now(context.Background())
	ps, pe := firstPeriodFromStart(now, time.UTC)
	sub, err := svc.store.(*memStore).create(context.Background(), "t1", domain.Subscription{
		Code: "sub-end", DisplayName: "End", CustomerID: "cus_1", Status: domain.SubscriptionActive,
		StartedAt: &ps, CurrentBillingPeriodStart: &ps, CurrentBillingPeriodEnd: &pe, NextBillingAt: &pe,
		PlanID: "pln_1",
	})
	if err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	return sub.ID
}

// activeOf is cus_1's active record in svc's store.
func activeOf(t *testing.T, svc *Service) domain.Subscription {
	t.Helper()
	sub, found, err := svc.store.ActiveByCustomer(context.Background(), "t1", "cus_1")
	if err != nil || !found {
		t.Fatalf("active record of cus_1: found %v, err %v", found, err)
	}
	return sub
}

func TestEndPlan(t *testing.T) {
	ctx := context.Background()

	t.Run("PR-10: the final invoice is billed on EndPlan (covers partial-period usage gap)", func(t *testing.T) {
		// Pre-fix: mid-period immediate cancel generated NO final
		// invoice. Customer's partial-period usage went uncaptured
		// (revenue leak). Fix: EndPlan also calls
		// PlanCancelBill, which prices the usage of
		// [period_start, canceled_at].
		svcWithBiller := newPlanSvc(newMemStore(), nil)
		fb := &fakeBiller{}
		svcWithBiller.SetBiller(fb)
		seedActiveSub(t, svcWithBiller)
		if _, err := svcWithBiller.EndPlan(ctx, "t1", "cus_1"); err != nil {
			t.Fatalf("end plan: %v", err)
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
		svcWithBiller := newPlanSvc(store, nil)
		fb := &fakeBiller{finalCancelErr: fmt.Errorf("invoice insert failed")}
		svcWithBiller.SetBiller(fb)
		id := seedActiveSub(t, svcWithBiller)
		finalizedBefore := fb.finalizeCalls
		if _, err := svcWithBiller.EndPlan(ctx, "t1", "cus_1"); err == nil {
			t.Fatal("a final-on-cancel billing failure must fail EndPlan (atomic), not leave an uninvoiced canceled sub")
		}
		// The cancel must have rolled back — the sub is still active, not canceled.
		after, gerr := store.Get(ctx, "t1", id)
		if gerr != nil {
			t.Fatalf("get after rollback: %v", gerr)
		}
		if after.Status != domain.SubscriptionActive {
			t.Errorf("cancel must roll back on a final-invoice failure; status=%q, want active", after.Status)
		}
		// The collection after commit must NOT run when the cancel didn't commit.
		if fb.finalizeCalls != finalizedBefore {
			t.Errorf("FinalizeCancelInvoice ran %d time(s) after a rolled-back cancel, want 0", fb.finalizeCalls-finalizedBefore)
		}
	})

	t.Run("ADR-056 a write failure in the cancel tx fails the cancel and rolls it back", func(t *testing.T) {
		// The final invoice is written in the cancel tx, so a failure there is
		// the cancel's failure: nothing commits and nothing runs after commit;
		// the caller retries.
		store := newMemStore()
		svcWithBiller := newPlanSvc(store, nil)
		fb := &fakeBiller{}
		svcWithBiller.SetBiller(fb)
		id := seedActiveSub(t, svcWithBiller)
		fb.writeErr = fmt.Errorf("invoice insert failed")
		finalizedBefore := fb.finalizeCalls
		if _, err := svcWithBiller.EndPlan(ctx, "t1", "cus_1"); err == nil {
			t.Fatal("a write error in the cancel tx must fail the cancel")
		}
		after, gerr := store.Get(ctx, "t1", id)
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
}

// After a cancel commits, its final invoice is collected
// (FinalizeCancelInvoice), and the caller's context ending right after the
// commit does not stop that: the API request's timeout or a client
// disconnect.
//
// Mutation: collect on the caller's ctx → the leg sees context.Canceled.
func TestEndPlan_CollectsTheFinalInvoiceAfterCommit_EvenIfTheCallerStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := newPlanSvc(newMemStore(), nil)
	fb := &fakeBiller{}
	svc.SetBiller(fb)
	seedActiveSub(t, svc)
	fb.finalCancelInv = domain.Invoice{ID: "inv_final", Currency: "USD"}
	fb.onAfterCommit = cancel // the request ends as the cancel commits

	if _, err := svc.EndPlan(ctx, "t1", "cus_1"); err != nil {
		t.Fatalf("EndPlan: %v", err)
	}
	if !slices.Equal(fb.postCommit, []string{"finalize:inv_final"}) || !slices.Equal(fb.postCommitCtxErr, []error{nil}) {
		t.Errorf("post-commit legs %v saw ctx.Err() = %v, want [finalize:inv_final] with no error: the final invoice must be collected whatever the caller does", fb.postCommit, fb.postCommitCtxErr)
	}
}

// The collect of a cancel's final invoice ends with its run when it is stuck.
// The cancel stands.
func TestEndPlan_StuckCollect_EndsAtItsDeadline(t *testing.T) {
	svc := newPlanSvc(newMemStore(), nil)
	fb := &fakeBiller{finalCancelInv: domain.Invoice{ID: "inv_final", Currency: "USD"}}
	svc.SetBiller(fb)
	id := seedActiveSub(t, svc)
	fb.stuck = true
	ctx, cancel := run.Detach(context.Background(), 200*time.Millisecond)
	defer cancel()

	got, err := svc.EndPlan(ctx, "t1", "cus_1")
	if sub, _ := svc.store.Get(ctx, "t1", id); err != nil || sub.Status != domain.SubscriptionCanceled || got.FinalInvoiceID != "inv_final" {
		t.Fatalf("EndPlan: %s, final %q, %v; want canceled with its final invoice", sub.Status, got.FinalInvoiceID, err)
	}
	if !slices.Equal(fb.postCommitCtxErr, []error{context.DeadlineExceeded}) {
		t.Errorf("the collect ended with %v, want its deadline", fb.postCommitCtxErr)
	}
}

// fakeBiller captures the billing calls a subscription change makes, for the
// ADR-031 / ADR-056 tests.
type fakeBiller struct {
	finalCalls     int
	finalCancelErr error
	finalCancelInv domain.Invoice
	finalizedAt    []time.Time // the instant each FinalizeCancelInvoice ran on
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
	// per FinalizeCancelInvoice.
	postCommit []string
	// onAfterCommit runs inside the cancel writer's afterCommit,
	// right after the cancel commits; a test ends the caller's context here.
	onAfterCommit func()
	// postCommitCtxErr is ctx.Err() as each post-commit leg saw it, in
	// postCommit's order.
	postCommitCtxErr []error
	// stuck makes FinalizeCancelInvoice wait until its context ends, for
	// ten seconds at most.
	stuck bool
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

func (f *fakeBiller) FinalizeCancelInvoice(ctx context.Context, _ domain.Subscription, inv domain.Invoice) {
	f.finalizeCalls++
	f.finalizedAt = append(f.finalizedAt, clock.Now(ctx))
	f.postCommit = append(f.postCommit, "finalize:"+inv.ID)
	if f.stuck {
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
		}
	}
	f.postCommitCtxErr = append(f.postCommitCtxErr, ctx.Err())
}

// fakeCustomerReader answers every customer read with cust.
type fakeCustomerReader struct{ cust domain.Customer }

func (f *fakeCustomerReader) Get(_ context.Context, _, _ string) (domain.Customer, error) {
	return f.cust, nil
}

// fakePlanReader returns plans by id, without standing up the pricing
// package.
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

	ctx = clock.WithEffectiveNow(ctx, creation)
	svc := newPlanSvc(newMemStore(), nil)
	svc.SetSettingsReader(fakeSettings{tz: "Asia/Kolkata"})

	if _, err := svc.MovePlan(ctx, "t1", "cus_1", "pln_1"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sub := activeOf(t, svc)
	if sub.CurrentBillingPeriodStart == nil || !sub.CurrentBillingPeriodStart.Equal(expectedStart) {
		t.Errorf("calendar periodStart: got %v, want %v", sub.CurrentBillingPeriodStart, expectedStart)
	}
	if sub.CurrentBillingPeriodEnd == nil || !sub.CurrentBillingPeriodEnd.Equal(expectedEnd) {
		t.Errorf("calendar periodEnd: got %v, want %v", sub.CurrentBillingPeriodEnd, expectedEnd)
	}

	// SettingsReader nil → UTC fallback, behaviour stays correct.
	// Operators who haven't configured a TZ get the same shape, just
	// against the UTC clock instead.
	svcUTC := newPlanSvc(newMemStore(), nil)
	if _, err := svcUTC.MovePlan(ctx, "t1", "cus_1", "pln_1"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	subUTC := activeOf(t, svcUTC)
	// 14:00 IST = 08:30 UTC, so the UTC start-of-day is May 1 00:00
	// UTC = April 30 18:30 IST. The snap targets UTC midnight here.
	expectedUTCStart := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	if !subUTC.CurrentBillingPeriodStart.Equal(expectedUTCStart) {
		t.Errorf("UTC fallback periodStart: got %v, want %v", subUTC.CurrentBillingPeriodStart, expectedUTCStart)
	}
}

// TestPeriodAnchoring: a move's first billing period starts
// on the create day and ends on the first of the next month.
func TestPeriodAnchoring(t *testing.T) {
	// A mid-month "now", so the first period is a short one. UTC for all
	// snaps: no tenant TZ surprises.
	now := time.Date(2025, 11, 29, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()

	t.Run("move on a month boundary → full cycle, no stub", func(t *testing.T) {
		// Moved on Dec 1: the period starts on a calendar boundary, so
		// it is a full cycle Dec 1 → Jan 1, not an empty stub.
		onBoundary := time.Date(2025, 12, 1, 9, 0, 0, 0, time.UTC)
		svc := newPlanSvc(newMemStore(), nil)
		if _, err := svc.MovePlan(clock.WithEffectiveNow(ctx, onBoundary), "t1", "cus_1", "pln_1"); err != nil {
			t.Fatalf("MovePlan: %v", err)
		}
		sub := activeOf(t, svc)
		wantPeriodStart := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)
		wantPeriodEnd := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if !sub.CurrentBillingPeriodStart.Equal(wantPeriodStart) {
			t.Errorf("period_start: got %v, want %v", sub.CurrentBillingPeriodStart, wantPeriodStart)
		}
		if !sub.CurrentBillingPeriodEnd.Equal(wantPeriodEnd) {
			t.Errorf("period_end: got %v, want %v (full cycle, no stub)", sub.CurrentBillingPeriodEnd, wantPeriodEnd)
		}
	})

	t.Run("move → period starts on the move day, NOT month start", func(t *testing.T) {
		svc := newPlanSvc(newMemStore(), nil)
		if _, err := svc.MovePlan(clock.WithEffectiveNow(ctx, now), "t1", "cus_1", "pln_1"); err != nil {
			t.Fatalf("MovePlan: %v", err)
		}
		sub := activeOf(t, svc)
		// period_start = the move instant snapped to its day (Nov 29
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
}

// TestMovePlan_WithNoInstantStampsWallClock: with no instant bound, MovePlan
// stamps wall-clock time.
func TestMovePlan_WithNoInstantStampsWallClock(t *testing.T) {
	svc := newPlanSvc(newMemStore(), nil)

	before := time.Now().UTC()
	_, err := svc.MovePlan(context.Background(), "t1", "cus_1", "pln_1")
	after := time.Now().UTC()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sub := activeOf(t, svc)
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
		svc := newPlanSvc(store, nil)
		// Seed a sub directly via the store, so the mutator runs on a row
		// it did not make.
		sub, err := store.create(context.Background(), "t1", domain.Subscription{
			Code:        "sub-pinned",
			DisplayName: "Pinned",
			CustomerID:  "cus_1",
			Status:      status,
			PlanID:      "pln_1",
		})
		if err != nil {
			t.Fatalf("seed sub: %v", err)
		}
		return svc, sub
	}

	// Every contract case names the mutator, the precondition status,
	// and runs the action. The assertion is uniform: UpdatedAt (or
	// CanceledAt) on the returned domain object must equal frozen.
	t.Run("EndPlan", func(t *testing.T) {
		svc, sub := newPinned(t, domain.SubscriptionActive)
		if _, err := svc.EndPlan(decided, "t1", "cus_1"); err != nil {
			t.Fatalf("EndPlan: %v", err)
		}
		out, err := svc.store.Get(decided, "t1", sub.ID)
		if err != nil {
			t.Fatalf("read the ended record: %v", err)
		}
		if out.CanceledAt == nil || !out.CanceledAt.Equal(frozen) {
			t.Errorf("canceled_at: got %v, want %v (frozen)", out.CanceledAt, frozen)
		}
		if !out.UpdatedAt.Equal(frozen) {
			t.Errorf("updated_at: got %v, want %v (frozen)", out.UpdatedAt, frozen)
		}
	})
}
