package pricing_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// A PATCH writes only the fields it sends: a rename that waits for another
// write of the meter keeps the unit that write set.
func TestMeterRename_KeepsAConcurrentChange(t *testing.T) {
	db := testutil.SetupTestDB(t)
	svc := pricing.NewService(pricing.NewPostgresStore(db))
	tenantID := testutil.CreateTestTenant(t, db, "meter rename race")
	ctx := postgres.WithLivemode(context.Background(), false)
	m, err := svc.CreateMeter(ctx, tenantID, pricing.CreateMeterInput{EventName: "stale_rename", Name: "Stale"})
	if err != nil {
		t.Fatalf("create meter: %v", err)
	}

	other, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(other)
	if _, err := other.ExecContext(ctx, `UPDATE meters SET unit = 'tokens' WHERE id = $1`, m.ID); err != nil {
		t.Fatalf("hold meter update: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		name := "Renamed"
		_, err := svc.UpdateMeter(ctx, tenantID, m.ID, pricing.UpdateMeterInput{Name: &name})
		done <- err
	}()
	testutil.WaitForLockWaiter(t, ctx, testutil.AdminPool(t), "UPDATE meters SET name")
	if err := other.Commit(); err != nil {
		t.Fatalf("commit other write: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("rename: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the rename never finished")
	}
	got, err := svc.GetMeter(ctx, tenantID, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "Renamed" || got.Unit != "tokens" {
		t.Errorf("name %q, unit %q; want Renamed and the other write's tokens", got.Name, got.Unit)
	}
}
