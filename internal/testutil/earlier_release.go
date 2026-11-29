package testutil

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// Releases before migration 00254 could change a subscription's items in
// the middle of a period: move an item to another plan or quantity at once,
// add an item, or remove one. A period holding such a change is still closed
// and read after an upgrade. These fixtures write the rows that change left
// in subscription_items and billing_intervals, so the readers can be tested
// on them. Nothing writes these rows now.

// EarlierReleaseItemChange moves itemID to planID and qty at `at`: it seals
// the item's open billing interval there and opens the next one, with the
// source the earlier release wrote ("plan" for a plan change, "quantity"
// for a change of quantity). A change at the instant the open interval
// starts leaves it zero-width, as the earlier release did.
func EarlierReleaseItemChange(t *testing.T, ctx context.Context, db *postgres.DB, tenantID, itemID string, at time.Time, planID string, qty int64, source string) {
	t.Helper()
	earlierReleaseWrite(t, ctx, db, tenantID, func(exec execFunc) {
		exec(`UPDATE subscription_items
		      SET plan_id = $1, quantity = $2, plan_changed_at = CASE WHEN plan_id = $1 THEN plan_changed_at ELSE $3 END, updated_at = $3
		      WHERE id = $4 AND deleted_at IS NULL`,
			planID, qty, at, itemID)
		exec(`UPDATE billing_intervals SET ends_at = $1
		      WHERE subscription_item_id = $2 AND ends_at IS NULL AND starts_at <= $1`,
			at, itemID)
		exec(`INSERT INTO billing_intervals (tenant_id, subscription_id, subscription_item_id, plan_id, quantity, starts_at, source)
		      SELECT tenant_id, subscription_id, id, $1, $2, $3, $4 FROM subscription_items WHERE id = $5`,
			planID, qty, at, source, itemID)
	})
}

// EarlierReleaseItemRemoval removes itemID at `at`: it seals the item's open
// billing interval there and soft-deletes the item at the same instant.
func EarlierReleaseItemRemoval(t *testing.T, ctx context.Context, db *postgres.DB, tenantID, itemID string, at time.Time) {
	t.Helper()
	earlierReleaseWrite(t, ctx, db, tenantID, func(exec execFunc) {
		exec(`UPDATE billing_intervals SET ends_at = $1 WHERE subscription_item_id = $2 AND ends_at IS NULL`, at, itemID)
		exec(`UPDATE subscription_items SET deleted_at = $1, updated_at = $1 WHERE id = $2 AND deleted_at IS NULL`, at, itemID)
	})
}

// EarlierReleaseItemAddition adds an item on planID at qty to subID and
// opens its billing interval at `at`, with the source "add". The earlier
// release opened an item added on the period's first calendar day at the
// period start; a caller wanting that passes the period start. It returns
// the new item's id.
func EarlierReleaseItemAddition(t *testing.T, ctx context.Context, db *postgres.DB, tenantID, subID, planID string, qty int64, at time.Time) string {
	t.Helper()
	var itemID string
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("earlier-release item addition: begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO subscription_items (tenant_id, subscription_id, plan_id, quantity, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $5)
		RETURNING id`, tenantID, subID, planID, qty, at).Scan(&itemID); err != nil {
		t.Fatalf("earlier-release item addition: insert item: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO billing_intervals (tenant_id, subscription_id, subscription_item_id, plan_id, quantity, starts_at, source)
		VALUES ($1, $2, $3, $4, $5, $6, 'add')`, tenantID, subID, itemID, planID, qty, at); err != nil {
		t.Fatalf("earlier-release item addition: open interval: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("earlier-release item addition: commit: %v", err)
	}
	return itemID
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
