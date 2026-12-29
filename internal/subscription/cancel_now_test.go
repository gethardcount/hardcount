package subscription

import (
	"context"
	"database/sql"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
)

// cancelWithBill runs the store's cancel (CancelTx) at `at` against
// expected, with billFn, in a transaction of its own that holds the
// customer-rules lock, as a plan's end runs it. It is subscriptiontest's
// CancelWithBill, which this package's tests cannot import (import cycle).
func cancelWithBill(ctx context.Context, store *PostgresStore, tenantID, id string, expected PeriodSnapshot, at time.Time, billFn func(tx *sql.Tx, canceled domain.Subscription) error) (domain.Subscription, error) {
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

// cancelNow cancels a subscription at clock.Now(ctx) with no bill, for tests
// that need a canceled row: it reads the row and cancels it against that
// snapshot (cancelWithBill). A canceled row answers "already terminated".
func cancelNow(ctx context.Context, store *PostgresStore, tenantID, id string) (domain.Subscription, error) {
	sub, err := store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.Subscription{}, err
	}
	return cancelWithBill(ctx, store, tenantID, id, SnapshotOf(sub), clock.Now(ctx), nil)
}
