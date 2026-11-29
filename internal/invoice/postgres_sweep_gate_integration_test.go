package invoice_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/invoice"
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

// A failed invoice with no dunning run, past the cool-off, is listed for the
// dunning backfill: one-offs (no subscription) included.
func TestListFailedWithoutDunningRun_ListsFailedInvoicesWithNoRun(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	store := invoice.NewPostgresStore(db)

	// updated_at is set two hours in the past so both rows satisfy the sweep's
	// `updated_at < olderThan` grace window (olderThan = now, below).
	oneOff := seedSweepInvoice(t, ctx, db, "Dunning Enroll One-Off", `
		UPDATE invoices SET subscription_id = NULL, payment_status = 'failed',
		       status = 'finalized', amount_due_cents = 1000,
		       updated_at = now() - interval '2 hours'
		 WHERE id = $1`)
	cycle := seedSweepInvoice(t, ctx, db, "Dunning Enroll Cycle", `
		UPDATE invoices SET payment_status = 'failed', status = 'finalized',
		       amount_due_cents = 1000,
		       updated_at = now() - interval '2 hours'
		 WHERE id = $1`)

	failed, err := store.ListFailedWithoutDunningRun(ctx, time.Now(), 200)
	if err != nil {
		t.Fatalf("ListFailedWithoutDunningRun: %v", err)
	}
	got := map[string]bool{}
	for _, inv := range failed {
		got[inv.ID] = true
	}
	if !got[oneOff] || !got[cycle] {
		t.Errorf("listed %v, want both the one-off %s and the cycle invoice %s", got, oneOff, cycle)
	}
}
