package subscription

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// C10 (D08 §4.21): every subscription writer that references more than one
// plan takes them in ascending id, in one statement, right after its
// subscription row.
//
// A writer of plan content that takes several plans takes them FOR UPDATE in
// ascending id, in one statement (ADR-130 §8 step 2). D05's meter edit was
// such a writer until ADR-130 deleted it; here a test transaction plays it
// (planWriter), so the rule stays tested for the next one. A subscription
// writer's foreign-key checks take FOR KEY SHARE on each plan it references,
// in the order its statements reach them. Hardcount refuses one subscription
// whose plans both bill one meter (rejectMeterOverlap), so a writer that
// references two plans references plans that bill different meters, and can
// deadlock only with two plan writers
// (TestPlanLockOrder_NoDeadlockAcrossTwoPlanWriters).
//
// The race is made deterministic with a plan edit (UPDATE plans, FOR NO KEY
// UPDATE) held open on one plan. It stops a plan writer after it has locked
// the plans before that one, the window a real write lands in. It does not
// stop the subscription writer's FOR KEY SHARE on that plan, which that lock
// mode does not conflict with. When all wait, the plan edit rolls back.

// lockOrderPS and lockOrderPE bound every fixture subscription's period.
var (
	lockOrderPS = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	lockOrderPE = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
)

type lockOrderRig struct {
	ctx      context.Context
	db       *postgres.DB
	admin    *sql.DB
	tenantID string
	custID   string
	store    *PostgresStore
	pricing  *pricing.Service
}

func newLockOrderRig(t *testing.T) *lockOrderRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "plan lock order")
	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_lock_order", DisplayName: "Lock Order",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	store := NewPostgresStore(db)
	svc := pricing.NewService(pricing.NewPostgresStore(db))
	svc.SetSubscriptionPlanUsageReader(store)
	return &lockOrderRig{
		ctx: ctx, db: db, admin: testutil.AdminPool(t), tenantID: tenantID,
		custID: cust.ID, store: store, pricing: svc,
	}
}

// planWriter is a writer of plan content that takes the plans that price
// meterID FOR UPDATE, in ascending id, in one statement, then commits.
func (r *lockOrderRig) planWriter(meterID string) error {
	tx, err := r.admin.BeginTx(r.ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(r.ctx, `
		SELECT 1 FROM plans WHERE id IN (SELECT plan_id FROM plan_prices WHERE meter_id = $1)
		ORDER BY id FOR UPDATE /* plan writer */`, meterID); err != nil {
		return err
	}
	return tx.Commit()
}

// meterPlans creates a meter and two monthly plans that both price it. lo is
// the plan with the lower id in the database's order, hi the other.
func (r *lockOrderRig) meterPlans(t *testing.T, key string) (meterID string, lo, hi domain.Plan) {
	t.Helper()
	m, err := r.pricing.CreateMeter(r.ctx, r.tenantID, pricing.CreateMeterInput{
		EventName: key, Name: key, Unit: "tokens", Aggregation: "sum",
	})
	if err != nil {
		t.Fatalf("create meter %s: %v", key, err)
	}
	var plans []domain.Plan
	for _, code := range []string{key + "-one", key + "-two"} {
		plans = append(plans, createPlanPricing(t, r.db, r.ctx, r.tenantID, domain.Plan{
			Code: code, Name: code, Currency: "USD",
			BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInArrears,
			BaseAmountCents: 1000, Status: domain.PlanActive,
		}, m.ID))
	}
	var first string
	if err := r.admin.QueryRowContext(r.ctx,
		`SELECT id FROM plans WHERE id IN ($1, $2) ORDER BY id LIMIT 1`, plans[0].ID, plans[1].ID,
	).Scan(&first); err != nil {
		t.Fatalf("order plans: %v", err)
	}
	if first == plans[0].ID {
		return m.ID, plans[0], plans[1]
	}
	return m.ID, plans[1], plans[0]
}

// sub creates a subscription in the given status over lockOrderPS to
// lockOrderPE with one item, on plan.
func (r *lockOrderRig) sub(t *testing.T, code string, status domain.SubscriptionStatus, plan domain.Plan) domain.Subscription {
	t.Helper()
	in := domain.Subscription{
		Code: code, DisplayName: code, CustomerID: r.custID,
		Status: status, BillingTime: domain.BillingTimeCalendar,
		CurrentBillingPeriodStart: &lockOrderPS,
		CurrentBillingPeriodEnd:   &lockOrderPE,
		NextBillingAt:             &lockOrderPE,
		Items:                     []domain.SubscriptionItem{{PlanID: plan.ID, Quantity: 1}},
	}
	if status == domain.SubscriptionActive {
		in.StartedAt = &lockOrderPS
	}
	created, err := r.store.Create(clock.WithEffectiveNow(r.ctx, lockOrderPS), r.tenantID, in)
	if err != nil {
		t.Fatalf("create subscription %s: %v", code, err)
	}
	return created
}

// holdPlan opens a transaction that holds plan id as a plan edit does
// (UPDATE plans, FOR NO KEY UPDATE). The caller rolls it back.
func (r *lockOrderRig) holdPlan(t *testing.T, id string) *sql.Tx {
	t.Helper()
	tx, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.ExecContext(r.ctx, `UPDATE plans SET updated_at = updated_at WHERE id = $1`, id); err != nil {
		postgres.Rollback(tx)
		t.Fatalf("hold plan: %v", err)
	}
	return tx
}

// waitBlockedBy returns once a backend in the test database waits on a lock
// held by a backend whose statement contains blockerLike.
func waitBlockedBy(t *testing.T, ctx context.Context, admin *sql.DB, blockerLike string) {
	t.Helper()
	waitBlockedByN(t, ctx, admin, blockerLike, 1)
}

// waitBlockedByN is waitBlockedBy for n waiting backends.
func waitBlockedByN(t *testing.T, ctx context.Context, admin *sql.DB, blockerLike string, want int) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		var n int
		if err := admin.QueryRowContext(ctx, `
			SELECT count(*) FROM pg_stat_activity w
			WHERE w.datname = current_database() AND w.wait_event_type = 'Lock'
			  AND EXISTS (
			    SELECT 1 FROM pg_stat_activity b
			    WHERE b.pid = ANY(pg_blocking_pids(w.pid)) AND b.query ILIKE $1)
		`, "%"+blockerLike+"%").Scan(&n); err != nil {
			t.Fatalf("read pg_stat_activity: %v", err)
		}
		if n >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d backends blocked by a statement matching %q within 15s", n, want, blockerLike)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// planWriterStatement is text from planWriter's plan lock.
const planWriterStatement = "/* plan writer */"

// lockOrderWriter is one subscription writer under test. setup builds its
// fixture and returns the write, which must reference both plans it is given.
type lockOrderWriter struct {
	name  string
	setup func(t *testing.T, r *lockOrderRig, lo, hi domain.Plan) func(ctx context.Context) error
}

// twoMeterWriters reference two plans in a fixture the API accepts: their
// plans bill different meters. Hardcount refuses one subscription whose plans
// both bill one meter (rejectMeterOverlap), so these writers cannot deadlock
// with one plan writer alone. They can with two:
// TestPlanLockOrder_NoDeadlockAcrossTwoPlanWriters. lo and hi are the plans
// the writer references; it reaches hi first when nothing orders its plan
// locks.
var twoMeterWriters = []lockOrderWriter{
	{"create with two items", func(t *testing.T, r *lockOrderRig, lo, hi domain.Plan) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := r.store.Create(clock.WithEffectiveNow(ctx, lockOrderPS), r.tenantID, domain.Subscription{
				Code: "create", DisplayName: "create", CustomerID: r.custID,
				Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
				StartedAt:                 &lockOrderPS,
				CurrentBillingPeriodStart: &lockOrderPS,
				CurrentBillingPeriodEnd:   &lockOrderPE,
				NextBillingAt:             &lockOrderPE,
				Items:                     []domain.SubscriptionItem{{PlanID: hi.ID, Quantity: 1}, {PlanID: lo.ID, Quantity: 1}},
			})
			return err
		}
	}},
	// The first item's change is due onto hi, the second's onto lo; the
	// apply moves both in one statement, in the items' order.
	{"scheduled plan changes on two items applied at the period end", func(t *testing.T, r *lockOrderRig, lo, hi domain.Plan) func(context.Context) error {
		var items []domain.SubscriptionItem
		for _, code := range []string{"apply2-first-" + hi.Code, "apply2-second-" + hi.Code} {
			base := createPlanPricing(t, r.db, r.ctx, r.tenantID, domain.Plan{
				Code: code, Name: code, Currency: "USD",
				BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInArrears,
				BaseAmountCents: 1000, Status: domain.PlanActive,
			})
			items = append(items, domain.SubscriptionItem{PlanID: base.ID, Quantity: 1})
		}
		sub, err := r.store.Create(clock.WithEffectiveNow(r.ctx, lockOrderPS), r.tenantID, domain.Subscription{
			Code: "apply2-" + hi.Code, DisplayName: "apply2", CustomerID: r.custID,
			Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
			StartedAt:                 &lockOrderPS,
			CurrentBillingPeriodStart: &lockOrderPS,
			CurrentBillingPeriodEnd:   &lockOrderPE,
			NextBillingAt:             &lockOrderPE,
			Items:                     items,
		})
		if err != nil {
			t.Fatalf("create subscription: %v", err)
		}
		for i, to := range []domain.Plan{hi, lo} {
			if _, err := schedulePending(r.ctx, r.store, r.tenantID, itemOnPlan(t, sub, items[i].PlanID), to.ID, lockOrderPE); err != nil {
				t.Fatalf("schedule onto %s: %v", to.Code, err)
			}
		}
		return func(ctx context.Context) error {
			applied, err := r.store.ApplyDuePendingItemPlansAtomic(ctx, r.tenantID, sub.ID, lockOrderPE, lockOrderPE)
			if err == nil && len(applied.Swapped) != 2 {
				t.Errorf("the scheduled changes must apply to 2 items, applied %d", len(applied.Swapped))
			}
			return err
		}
	}},
}

// itemOnPlan returns the id of sub's item on planID.
func itemOnPlan(t *testing.T, sub domain.Subscription, planID string) string {
	t.Helper()
	for _, it := range sub.Items {
		if it.PlanID == planID {
			return it.ID
		}
	}
	t.Fatalf("subscription %s has no item on plan %s", sub.ID, planID)
	return ""
}

// twoMeterPlans creates meters m1 and m2 and three plans p < mid < q in the
// database's order: p bills m1, mid bills both, q bills m2. A subscription
// on p and q bills each meter once, so the API accepts it.
func (r *lockOrderRig) twoMeterPlans(t *testing.T, key string) (m1, m2 string, p, mid, q domain.Plan) {
	t.Helper()
	var meters []string
	for _, k := range []string{key + "-m1", key + "-m2"} {
		m, err := r.pricing.CreateMeter(r.ctx, r.tenantID, pricing.CreateMeterInput{
			EventName: k, Name: k, Unit: "tokens", Aggregation: "sum",
		})
		if err != nil {
			t.Fatalf("create meter %s: %v", k, err)
		}
		meters = append(meters, m.ID)
	}
	ps := pricing.NewPostgresStore(r.db)
	byID := map[string]domain.Plan{}
	var ids []string
	for i := range 3 {
		code := fmt.Sprintf("%s-%d", key, i)
		pl, err := ps.CreatePlan(r.ctx, r.tenantID, domain.Plan{
			Code: code, Name: code, Currency: "USD",
			BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInArrears,
			BaseAmountCents: 1000, Status: domain.PlanActive,
		})
		if err != nil {
			t.Fatalf("create plan %s: %v", code, err)
		}
		byID[pl.ID] = pl
		ids = append(ids, pl.ID)
	}
	rows, err := r.admin.QueryContext(r.ctx, `SELECT id FROM plans WHERE id = ANY($1) ORDER BY id`, ids)
	if err != nil {
		t.Fatalf("order plans: %v", err)
	}
	var ordered []domain.Plan
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan plan id: %v", err)
		}
		ordered = append(ordered, byID[id])
	}
	if err := rows.Close(); err != nil || len(ordered) != 3 {
		t.Fatalf("order plans: %d plans, err %v", len(ordered), err)
	}
	for i, ms := range [][]string{{meters[0]}, {meters[0], meters[1]}, {meters[1]}} {
		for _, m := range ms {
			if _, err := ps.WritePrice(r.ctx, r.tenantID, ordered[i].ID, pricing.PriceChange{
				Op: pricing.PriceAdd, MeterID: m, Shape: domain.PriceShape{Mode: domain.PricingPerUnit, UnitAmountCents: decimal.NewFromInt(1)},
			}, nil); err != nil {
				t.Fatalf("price %s on %s: %v", m, ordered[i].Code, err)
			}
		}
	}
	return meters[0], meters[1], ordered[0], ordered[1], ordered[2]
}

// TestPlanLockOrder_NoDeadlockAcrossTwoPlanWriters is C10: each subscription
// writer that references two plans, racing two plan writers. The API lets two
// plans onto one subscription only when they bill different meters. Plans
// p < mid < q; p bills m1, mid bills m1 and m2, q bills m2.
// The writer references p and q, and reaches q first when nothing orders its
// plan locks. Three transactions can then wait on each other:
//
//   - the writer of m2's plans holds mid and waits for q;
//   - the writer of m1's plans holds p and waits for mid;
//   - the subscription writer holds q and waits for p.
//
// A plan edit held open on q stops the m2 writer after mid.
func TestPlanLockOrder_NoDeadlockAcrossTwoPlanWriters(t *testing.T) {
	r := newLockOrderRig(t)
	svc := NewService(r.store, nil)
	svc.SetPlanReader(r.pricing)
	svc.SetPlanMeterReader(r.pricing)
	for i, w := range twoMeterWriters {
		t.Run(w.name, func(t *testing.T) {
			m1, m2, p, _, q := r.twoMeterPlans(t, "lockord2-"+string(rune('a'+i)))
			// The API accepts these two plans on one subscription.
			if err := svc.rejectMeterOverlap(r.ctx, r.tenantID, r.custID, "", "", []string{q.ID, p.ID}); err != nil {
				t.Fatalf("fixture refused by the meter-overlap guard: %v", err)
			}
			write := w.setup(t, r, p, q)

			hold := r.holdPlan(t, q.ID)
			defer postgres.Rollback(hold)

			edit := func(meterID string, done chan<- error) { done <- r.planWriter(meterID) }
			// The m2 writer holds mid and waits for q.
			edit2Done := make(chan error, 1)
			go edit(m2, edit2Done)
			testutil.WaitForLockWaiters(t, r.ctx, r.admin, planWriterStatement, 1)
			// The m1 writer holds p and waits for mid.
			edit1Done := make(chan error, 1)
			go edit(m1, edit1Done)
			testutil.WaitForLockWaiters(t, r.ctx, r.admin, planWriterStatement, 2)

			writeDone := make(chan error, 1)
			go func() { writeDone <- write(r.ctx) }()
			// The m1 writer waits on the m2 writer; the subscription writer
			// waits for p.
			waitBlockedByN(t, r.ctx, r.admin, planWriterStatement, 2)

			if err := hold.Rollback(); err != nil {
				t.Fatalf("release the plan edit: %v", err)
			}

			var edit1Err, edit2Err, writeErr error
			for range 3 {
				select {
				case edit1Err = <-edit1Done:
				case edit2Err = <-edit2Done:
				case writeErr = <-writeDone:
				case <-time.After(20 * time.Second):
					t.Fatal("a plan writer or the subscription writer never finished")
				}
			}
			if postgres.IsDeadlock(edit1Err) || postgres.IsDeadlock(edit2Err) || postgres.IsDeadlock(writeErr) {
				t.Fatalf("deadlock (40P01): m1 writer err=%v, m2 writer err=%v, subscription writer err=%v", edit1Err, edit2Err, writeErr)
			}
			if writeErr != nil {
				t.Fatalf("subscription writer: %v", writeErr)
			}
			for _, err := range []error{edit1Err, edit2Err} {
				if err != nil {
					t.Fatalf("plan writer: %v", err)
				}
			}
		})
	}
}

// TestPlanLockOrder_LockStatementIsAscending pins the order inside the lock
// statement itself, whatever scan the planner picks. Postgres usually reads
// `id = ANY($1)` through the primary key, which returns ids in order anyway,
// so the race test above would not notice a statement that lost its ORDER BY.
// Here the transaction scans the table sequentially, and lo's live row is
// moved after hi's: without the ORDER BY the statement locks hi, then waits
// for lo.
func TestPlanLockOrder_LockStatementIsAscending(t *testing.T) {
	r := newLockOrderRig(t)
	_, lo, hi := r.meterPlans(t, "lockasc")
	// An update writes lo's new row version after hi's in the heap.
	if _, err := r.admin.ExecContext(r.ctx, `UPDATE plans SET updated_at = updated_at WHERE id = $1`, lo.ID); err != nil {
		t.Fatalf("move lo: %v", err)
	}

	guard, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		t.Fatalf("begin guard: %v", err)
	}
	defer postgres.Rollback(guard)
	if _, err := guard.ExecContext(r.ctx, `SELECT id FROM plans WHERE id = $1 FOR UPDATE`, lo.ID); err != nil {
		t.Fatalf("guard locks lo: %v", err)
	}

	writer, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		t.Fatalf("begin writer: %v", err)
	}
	defer postgres.Rollback(writer)
	if _, err := writer.ExecContext(r.ctx, `SET LOCAL enable_indexscan = off; SET LOCAL enable_bitmapscan = off`); err != nil {
		t.Fatalf("force a sequential scan: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- lockPlansTx(r.ctx, writer, []string{hi.ID, lo.ID}) }()
	waitBlockedBy(t, r.ctx, r.admin, "WHERE id = $1 FOR UPDATE")

	// The writer waits for lo, so it must not hold hi yet: an exclusive lock
	// on hi is free.
	probe, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		t.Fatalf("begin probe: %v", err)
	}
	defer postgres.Rollback(probe)
	if _, err := probe.ExecContext(r.ctx, `SELECT id FROM plans WHERE id = $1 FOR UPDATE NOWAIT`, hi.ID); err != nil {
		t.Errorf("the lock statement took hi before lo: %v", err)
	}
	postgres.Rollback(probe)

	if err := guard.Rollback(); err != nil {
		t.Fatalf("release lo: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("lock plans: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the lock statement never finished")
	}
}

// TestPlanLockOrder_SinglePlanWritersLockFirst covers the writers that
// reference one plan. One lock alone cannot deadlock against a plan writer,
// so the test pins where it is taken: with the plan held FOR UPDATE, as a
// plan writer holds it, the writer waits in its plan-lock statement, before any
// write that references the plan.
func TestPlanLockOrder_SinglePlanWritersLockFirst(t *testing.T) {
	r := newLockOrderRig(t)
	schedule := func(ctx context.Context, sub domain.Subscription, plan domain.Plan) error {
		_, err := schedulePending(ctx, r.store, r.tenantID, sub.Items[0].ID, plan.ID, lockOrderPE)
		return err
	}
	cases := []struct {
		name string
		// prepare runs before the plan is held.
		prepare func(ctx context.Context, sub domain.Subscription, plan domain.Plan) error
		write   func(ctx context.Context, sub domain.Subscription, plan domain.Plan) error
	}{
		{"scheduled plan change", nil, schedule},
		{"scheduled plan change applied at the period end", schedule, func(ctx context.Context, sub domain.Subscription, _ domain.Plan) error {
			_, err := r.store.ApplyDuePendingItemPlansAtomic(ctx, r.tenantID, sub.ID, lockOrderPE, lockOrderPE)
			return err
		}},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, lo, hi := r.meterPlans(t, "lockone-"+string(rune('a'+i)))
			sub := r.sub(t, "one-"+string(rune('a'+i)), domain.SubscriptionActive, lo)
			if c.prepare != nil {
				if err := c.prepare(r.ctx, sub, hi); err != nil {
					t.Fatalf("prepare: %v", err)
				}
			}

			hold, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			defer postgres.Rollback(hold)
			if _, err := hold.ExecContext(r.ctx, `SELECT id FROM plans WHERE id = $1 FOR UPDATE`, hi.ID); err != nil {
				t.Fatalf("hold plan: %v", err)
			}

			done := make(chan error, 1)
			go func() { done <- c.write(r.ctx, sub, hi) }()
			testutil.WaitForLockWaiter(t, r.ctx, r.admin, "ORDER BY id FOR KEY SHARE")

			if err := hold.Rollback(); err != nil {
				t.Fatalf("release plan: %v", err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("writer: %v", err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("the writer never finished")
			}
		})
	}
}
