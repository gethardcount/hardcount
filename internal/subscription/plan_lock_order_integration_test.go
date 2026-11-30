package subscription

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// Every subscription writer references one plan: a create its plan, a
// scheduled plan change the plan it schedules, and the period close's apply
// the plan it moves onto. The write's foreign-key check takes that plan FOR
// KEY SHARE, so a price write on the plan, which holds it FOR UPDATE,
// commits before or after the subscription write, never during (ADR-130
// §4). A writer that takes one plan lock cannot deadlock with plan writers,
// whatever order they take plans in (D08 §4.21).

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
// lockOrderPE on plan.
func (r *lockOrderRig) sub(t *testing.T, code string, status domain.SubscriptionStatus, plan domain.Plan) domain.Subscription {
	t.Helper()
	in := domain.Subscription{
		Code: code, DisplayName: code, CustomerID: r.custID,
		Status: status, BillingTime: domain.BillingTimeCalendar,
		CurrentBillingPeriodStart: &lockOrderPS,
		CurrentBillingPeriodEnd:   &lockOrderPE,
		NextBillingAt:             &lockOrderPE,
		PlanID:                    plan.ID,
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

// TestPlanLock_WritersWaitForAPlanWriter: each subscription writer takes the
// plan it references FOR KEY SHARE, so with the plan held FOR UPDATE, as a
// price write holds it, the writer waits, and goes on once the plan is
// released. It references no other plan: after the wait it finishes while
// the subscription's current plan stays held FOR UPDATE by another
// transaction.
func TestPlanLock_WritersWaitForAPlanWriter(t *testing.T) {
	r := newLockOrderRig(t)
	schedule := func(ctx context.Context, sub domain.Subscription, plan domain.Plan) error {
		_, err := schedulePending(ctx, r.store, r.tenantID, sub.ID, plan.ID, lockOrderPE)
		return err
	}
	cases := []struct {
		name string
		// onLo makes a subscription on lo for the write to change. The
		// create makes its own: a subscription on lo would bill the meter it
		// shares with hi, and the create would be refused.
		onLo bool
		// prepare runs before the plan is held.
		prepare func(ctx context.Context, sub domain.Subscription, plan domain.Plan) error
		write   func(ctx context.Context, sub domain.Subscription, plan domain.Plan) error
	}{
		{"create", false, nil, func(ctx context.Context, _ domain.Subscription, plan domain.Plan) error {
			_, err := r.store.Create(clock.WithEffectiveNow(ctx, lockOrderPS), r.tenantID, domain.Subscription{
				Code: "create-" + plan.Code, DisplayName: "create", CustomerID: r.custID,
				Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
				StartedAt:                 &lockOrderPS,
				CurrentBillingPeriodStart: &lockOrderPS,
				CurrentBillingPeriodEnd:   &lockOrderPE,
				NextBillingAt:             &lockOrderPE,
				PlanID:                    plan.ID,
			})
			return err
		}},
		{"scheduled plan change", true, nil, schedule},
		{"scheduled plan change applied at the period end", true, schedule, func(ctx context.Context, sub domain.Subscription, _ domain.Plan) error {
			_, err := r.store.ApplyDuePlanChange(ctx, r.tenantID, sub.ID, lockOrderPE, lockOrderPE)
			return err
		}},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, lo, hi := r.meterPlans(t, "lockone-"+string(rune('a'+i)))
			// The write references hi; a subscription it changes is on lo.
			var sub domain.Subscription
			if c.onLo {
				sub = r.sub(t, "one-"+string(rune('a'+i)), domain.SubscriptionActive, lo)
			}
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
			if _, err := hold.ExecContext(r.ctx, `SELECT id FROM plans WHERE id = $1 FOR UPDATE /* plan held */`, hi.ID); err != nil {
				t.Fatalf("hold plan: %v", err)
			}
			current, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			defer postgres.Rollback(current)
			if _, err := current.ExecContext(r.ctx, `SELECT id FROM plans WHERE id = $1 FOR UPDATE`, lo.ID); err != nil {
				t.Fatalf("hold the current plan: %v", err)
			}

			done := make(chan error, 1)
			go func() { done <- c.write(r.ctx, sub, hi) }()
			waitBlockedBy(t, r.ctx, r.admin, "/* plan held */")

			if err := hold.Rollback(); err != nil {
				t.Fatalf("release plan: %v", err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("writer: %v", err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("the writer never finished: it waits for a plan other than the one it references")
			}
		})
	}
}
