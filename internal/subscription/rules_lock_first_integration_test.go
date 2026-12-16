package subscription

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// A plan start (CreateOnPlanTx) takes the customer-rules lock before it reads
// its plan, the order ADR-130 §8 sets. The test holds the customer's key on
// one transaction and the plan FOR UPDATE on another, as a price write does.
// The create must wait for the key first, and for the plan only once the key
// is free.
//
// Mutation-verify: drop the take at the top of CreateOnPlanTx, or move it
// below the plan read → the create waits for the plan holder first, and the
// test fails.
func TestCreateOnPlanTx_TakesTheCustomerRulesLockBeforeThePlan(t *testing.T) {
	r := newLockOrderRig(t)
	_, plan, _ := r.meterPlans(t, "rulesfirst")

	// The create's transaction comes before the holders, so its cleanup runs
	// after theirs: on a failure the holders let go first, and the create's
	// rollback does not wait behind them.
	tx, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		t.Fatalf("begin the create: %v", err)
	}
	t.Cleanup(func() { postgres.Rollback(tx) })
	var c int
	if err := tx.QueryRowContext(r.ctx, `SELECT pg_backend_pid()`).Scan(&c); err != nil {
		t.Fatalf("read the create's backend: %v", err)
	}

	keyHolder, k := r.hold(t, func(tx *sql.Tx) error {
		return postgres.LockCustomerRulesTx(r.ctx, tx, r.tenantID, r.custID)
	})
	planHolder, p := r.hold(t, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(r.ctx, `SELECT 1 FROM plans WHERE id = $1 FOR UPDATE`, plan.ID)
		return err
	})
	started := time.Now().UTC()
	type result struct {
		sub   domain.Subscription
		found bool
		err   error
	}
	done := make(chan result, 1)
	go func() {
		sub, found, err := r.store.CreateOnPlanTx(r.ctx, tx, r.tenantID, domain.Subscription{
			CustomerID: r.custID, PlanID: plan.ID, Status: domain.SubscriptionActive,
			StartedAt: &started, CurrentBillingPeriodStart: &lockOrderPS, CurrentBillingPeriodEnd: &lockOrderPE,
		})
		if err == nil {
			err = tx.Commit()
		}
		done <- result{sub, found, err}
	}()

	if got := r.blockers(t, c); got != strconv.Itoa(k) {
		t.Fatalf("the create first waits for backend %s; want %d, the customer-rules key holder (the plan holder is %d)", got, k, p)
	}
	_ = keyHolder.Rollback()
	if got := r.blockers(t, c); got != strconv.Itoa(p) {
		t.Fatalf("with the key free, the create waits for backend %s; want %d, the plan holder", got, p)
	}
	_ = planHolder.Rollback()

	res := <-done
	if res.err != nil || !res.found || res.sub.PlanID != plan.ID {
		t.Fatalf("create: found=%v plan=%q err=%v; want found on %s", res.found, res.sub.PlanID, res.err, plan.ID)
	}
	var active int
	if err := r.admin.QueryRowContext(r.ctx,
		`SELECT count(*) FROM subscriptions WHERE customer_id = $1 AND status = 'active'`, r.custID,
	).Scan(&active); err != nil || active != 1 {
		t.Fatalf("active subscriptions: %d (%v), want 1", active, err)
	}
}

// hold runs take on a new admin transaction and returns it, open, with its
// backend's process id. The test rolls it back to let a waiter go on.
func (r *lockOrderRig) hold(t *testing.T, take func(tx *sql.Tx) error) (*sql.Tx, int) {
	t.Helper()
	tx, err := r.admin.BeginTx(r.ctx, nil)
	if err != nil {
		t.Fatalf("begin a holder: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	var pid int
	if err := tx.QueryRowContext(r.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatalf("read a holder's backend: %v", err)
	}
	if err := take(tx); err != nil {
		t.Fatalf("hold: %v", err)
	}
	return tx, pid
}

// blockers returns the backends pid waits for, as a comma list, once there is
// one. A lock just granted shows no blocker for a moment, so it polls.
func (r *lockOrderRig) blockers(t *testing.T, pid int) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		var got string
		if err := r.admin.QueryRowContext(context.Background(),
			`SELECT array_to_string(pg_blocking_pids($1), ',')`, pid).Scan(&got); err != nil {
			t.Fatalf("read the blockers of %d: %v", pid, err)
		}
		if got = strings.TrimSpace(got); got != "" {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("backend %d waited for nothing within 15s", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
