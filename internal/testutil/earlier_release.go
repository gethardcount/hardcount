package testutil

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// Releases before migration 00254 could move a subscription to another plan
// at once, in the middle of a period. A period holding such a change is
// still closed and read after an upgrade: its billing intervals hold one row
// per plan, one after the other. EarlierReleasePlanChange writes the rows
// that change left, so the readers can be tested on them. No production
// code writes them.

// EarlierReleasePlanChange moves subscription subID to planID at `at`: it
// closes the subscription's open billing interval there and opens the next
// one, with the source "plan" the earlier release wrote. A change at the
// instant the open interval starts leaves it zero-width, as the earlier
// release did.
func EarlierReleasePlanChange(t *testing.T, ctx context.Context, db *postgres.DB, tenantID, subID string, at time.Time, planID string) {
	t.Helper()
	earlierReleaseWrite(t, ctx, db, tenantID, func(exec execFunc) {
		exec(`UPDATE subscriptions SET plan_id = $1, updated_at = $2 WHERE id = $3`, planID, at, subID)
		exec(`UPDATE billing_intervals SET ends_at = $1
		      WHERE subscription_id = $2 AND ends_at IS NULL AND starts_at <= $1`,
			at, subID)
		exec(`INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, source)
		      SELECT tenant_id, id, $1, $2, 'plan' FROM subscriptions WHERE id = $3`,
			planID, at, subID)
	})
}

type execFunc func(query string, args ...any)

// earlierReleaseWrite runs write's statements in one tenant transaction.
// Each statement must change at least one row.
func earlierReleaseWrite(t *testing.T, ctx context.Context, db *postgres.DB, tenantID string, write func(exec execFunc)) {
	t.Helper()
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("earlier-release write: begin: %v", err)
	}
	defer postgres.Rollback(tx)
	write(func(query string, args ...any) {
		t.Helper()
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			t.Fatalf("earlier-release write: %v", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			t.Fatalf("earlier-release write changed no row: %s", query)
		}
	})
	if err := tx.Commit(); err != nil {
		t.Fatalf("earlier-release write: commit: %v", err)
	}
}
