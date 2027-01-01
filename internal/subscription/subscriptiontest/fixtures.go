// Package subscriptiontest holds test-only fixtures for the subscription
// domain. Nothing here is reachable from production code.
package subscriptiontest

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/subscription"
)

// Cancel cancels a subscription at clock.Now(ctx) with no bill, for tests
// that need a canceled row. It reads the row and cancels it against that
// snapshot (CancelWithBill). A canceled row answers "already terminated".
func Cancel(ctx context.Context, store *subscription.PostgresStore, tenantID, id string) (domain.Subscription, error) {
	sub, err := store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.Subscription{}, err
	}
	return CancelWithBill(ctx, store, tenantID, id, subscription.SnapshotOf(sub), clock.Now(ctx), nil)
}

// CancelWithBill runs the store's cancel (CancelTx) at `at` against
// expected, with billFn, in a transaction of its own that holds the
// customer-rules lock, as a plan's end runs it. It commits when the cancel
// and billFn succeed.
func CancelWithBill(ctx context.Context, store *subscription.PostgresStore, tenantID, id string, expected subscription.PeriodSnapshot, at time.Time, billFn func(tx *sql.Tx, canceled domain.Subscription) error) (domain.Subscription, error) {
	sub, err := store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.Subscription{}, err
	}
	var canceled domain.Subscription
	err = store.WithCustomerRulesLock(ctx, tenantID, sub.CustomerID, func(tx *sql.Tx, _ domain.CustomerStatus) error {
		if canceled, err = store.CancelTx(ctx, tx, id, expected, at); err != nil {
			return err
		}
		if billFn != nil {
			if err := billFn(tx, canceled); err != nil {
				return err
			}
		}
		return store.EnqueueCanceledTx(ctx, tx, canceled)
	})
	if err != nil {
		return domain.Subscription{}, err
	}
	return canceled, nil
}

// SetBillingCycle re-stamps a newly created subscription's period
// boundaries. It uses raw SQL on
// the app pool, scoped by RLS to tenantID. It is test-only on purpose.
// Production has no unguarded period writer: every closer (code that bills
// or moves a subscription's billing period) proves a
// subscription.PeriodSnapshot in its first statement (ADR-115). A fixture
// that rewinds a subscription to "due" has no snapshot to prove.
func SetBillingCycle(t *testing.T, ctx context.Context, db *postgres.DB, tenantID, subscriptionID string, start, end time.Time) {
	t.Helper()
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("subscriptiontest.SetBillingCycle: begin: %v", err)
	}
	defer postgres.Rollback(tx)
	res, err := tx.ExecContext(ctx, `
		UPDATE subscriptions
		   SET current_billing_period_start = $1,
		       current_billing_period_end   = $2,
		       updated_at                   = now()
		 WHERE id = $3
	`, start, end, subscriptionID)
	if err != nil {
		t.Fatalf("subscriptiontest.SetBillingCycle: update %s: %v", subscriptionID, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("subscriptiontest.SetBillingCycle: %s matched %d rows, want 1 (wrong tenant on ctx?)", subscriptionID, n)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("subscriptiontest.SetBillingCycle: commit: %v", err)
	}
}
