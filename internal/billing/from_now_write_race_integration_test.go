package billing_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/usage"
)

// TestFromNowWrite_BesideACloseAndACancel runs a real from_now price write
// beside a real period close, then beside a real cancel (playbook test 5).
// The write holds the plan's lock with its version saved: the price goes
// from 1c to 5c from that instant. 100 calls are used just after the
// version's valid_from (the database's clock dates it), then the bill runs.
// It reads the prices without the write, waits for the plan's lock at its
// proof (proveFromNowTx), and once the write commits it prices again: the
// 1000 calls before the write at 1c, the 100 after it at 5c, in two lines.
//
// Mutation: make proveFromNowTx return nil, or drop the lock from
// LatestFromNowTx, and neither bill waits for the write: each bills 1100c
// at 1c.
func TestFromNowWrite_BesideACloseAndACancel(t *testing.T) {
	for _, bill := range []string{"close", "cancel"} {
		t.Run(bill, func(t *testing.T) {
			f := newMeteredFixture(t, "From now beside a "+bill)
			ctx := postgres.WithLivemode(context.Background(), false)
			f.ingestUsage(t, ctx, 100, 10) // 1000 calls before the write

			writer, err := f.db.BeginTx(ctx, postgres.TxTenant, f.tenantID)
			if err != nil {
				t.Fatal(err)
			}
			defer postgres.Rollback(writer)
			if _, err := f.pricingSvc.LockPlanTx(ctx, writer, f.planID); err != nil {
				t.Fatal(err)
			}
			saved, err := f.pricingSvc.WritePricesLockedTx(ctx, writer, f.tenantID, f.planID, []domain.PlanPrice{
				{ID: f.priceID, PriceShape: domain.PriceShape{UnitAmountCents: decimal.NewFromInt(5)}},
			}, true)
			if err != nil {
				t.Fatalf("from_now edit: %v", err)
			}
			var validFrom time.Time
			if err := writer.QueryRowContext(ctx, `SELECT valid_from FROM plan_price_versions WHERE id = $1`, saved[0].VersionID).Scan(&validFrom); err != nil {
				t.Fatal(err)
			}
			// The bill's end is the server's clock, which may trail the
			// database's: wait until it has passed the event.
			after := validFrom.UTC().Add(time.Millisecond)
			time.Sleep(time.Until(after.Add(50 * time.Millisecond)))
			if _, err := f.usageSvc.Ingest(ctx, f.tenantID, usage.IngestInput{
				CustomerID: f.customerID, MeterID: f.meterID, Quantity: decimal.NewFromInt(100), Timestamp: &after,
			}); err != nil {
				t.Fatalf("ingest after the write: %v", err)
			}

			done := make(chan error, 1)
			switch bill {
			case "close":
				end := time.Now().UTC().Add(300 * time.Millisecond).Truncate(time.Microsecond)
				tx, err := f.db.BeginTx(ctx, postgres.TxTenant, f.tenantID)
				if err != nil {
					t.Fatal(err)
				}
				defer postgres.Rollback(tx)
				if _, err := tx.ExecContext(ctx, `UPDATE subscriptions SET current_billing_period_end = $1, next_billing_at = $1 WHERE id = $2`, end, f.subID); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Until(end.Add(100 * time.Millisecond)))
				go func() {
					_, failures := f.engine.RunCycleForTenant(ctx, f.tenantID, 50)
					if len(failures) > 0 {
						done <- failures[0].Err
						return
					}
					done <- nil
				}()
			case "cancel":
				f.subSvc.SetBiller(f.engine)
				f.subSvc.SetCustomerReader(customer.NewPostgresStore(f.db))
				go func() {
					_, err := f.subSvc.EndPlan(ctx, f.tenantID, f.customerID)
					done <- err
				}()
			}

			waiting := false
			for deadline := time.Now().Add(10 * time.Second); !waiting && time.Now().Before(deadline); {
				select {
				case err := <-done:
					t.Fatalf("the %s finished (%v) while the write held the plan; want it to wait", bill, err)
				case <-time.After(20 * time.Millisecond):
				}
				if err := f.db.Pool.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
			}
			if !waiting {
				t.Fatalf("the %s never waited on the plan's lock", bill)
			}
			if err := writer.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("%s: %v", bill, err)
			}

			invoices := f.listInvoices(t, ctx)
			if len(invoices) != 1 {
				t.Fatalf("%d invoices, want 1", len(invoices))
			}
			total, lines := usageLineTotal(t, f, ctx, invoices[0].ID)
			var amounts []int64
			for _, l := range lines {
				amounts = append(amounts, l.AmountCents)
			}
			slices.Sort(amounts)
			if total != 1500 || !slices.Equal(amounts, []int64{500, 1000}) {
				t.Errorf("usage lines %v (total %dc), want 1000c at 1c and 500c at 5c; 1100c means the bill missed the write", amounts, total)
			}
		})
	}
}
