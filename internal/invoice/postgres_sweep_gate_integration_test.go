package invoice_test

import (
	"context"
	"testing"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// seedSweepInvoice mutates a fresh draft invoice into the exact state a sweep
// scans for, in its own tenant (seedDraftInvoice pins a fixed customer
// external_id, so each row needs its own tenant; the sweeps scan cross-tenant
// under TxBypass, so one scan sees them all).
func seedSweepInvoice(t *testing.T, ctx context.Context, db *postgres.DB, name, sql string) string {
	t.Helper()
	tenantID := testutil.CreateTestTenant(t, db, name)
	id := seedDraftInvoice(t, db, tenantID)
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin seed tx: %v", err)
	}
	if _, err := tx.ExecContext(ctx, sql, id); err != nil {
		t.Fatalf("seed %s: %v", name, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seed tx: %v", err)
	}
	return id
}
