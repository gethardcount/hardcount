package usage_test

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
)

// TestAggregateForBillingPeriodByAgg is the parity contract for the batched
// aggregation. The method used to issue one query PER METER; it now issues one
// per DISTINCT aggregation function, so the risks worth pinning are (a) a mode
// landing on the wrong meter when several share a query, (b) a meter with no
// events in the period leaking in as a zero rather than being absent, and
// (c) the tenant_id predicate — added so Postgres can use the index — changing
// which rows are visible.
//
// (c) is the one that would be a money bug: the predicate is a performance
// fix, and it must be exactly redundant with the RLS the tx already applies.
func TestAggregateForBillingPeriodByAgg(t *testing.T) {
	db := testutil.SetupTestDB(t)
	// A secret key, the caller that may send the negative quantities below.
	ctx, cancel := context.WithTimeout(auth.WithCaller(postgres.WithLivemode(context.Background(), false),
		auth.Caller{KeyID: "key_test", KeyType: auth.KeyTypeSecret}), 30*time.Second)
	defer cancel()

	store := usage.NewPostgresStore(db)

	base := time.Now().Truncate(time.Hour)
	from := base.Add(-1 * time.Hour)
	to := base.Add(1 * time.Hour)

	t.Run("all modes in one call", func(t *testing.T) {
		tenantID := testutil.CreateTestTenant(t, db, "Agg Modes")
		customerID := insertTestCustomer(t, db, tenantID, "cus_modes")

		sumMeter := insertTestMeter(t, db, tenantID, "mtr_sum", "k_sum")
		maxMeter := insertTestMeter(t, db, tenantID, "mtr_max", "k_max")
		cntMeter := insertTestMeter(t, db, tenantID, "mtr_cnt", "k_cnt")
		lastMeter := insertTestMeter(t, db, tenantID, "mtr_last", "k_last")
		emptyMeter := insertTestMeter(t, db, tenantID, "mtr_empty", "k_empty")

		ingest(t, ctx, store, tenantID, customerID, sumMeter, decimal.NewFromInt(10), nil)
		ingest(t, ctx, store, tenantID, customerID, sumMeter, decimal.NewFromInt(20), nil)

		ingest(t, ctx, store, tenantID, customerID, maxMeter, decimal.NewFromInt(5), nil)
		ingest(t, ctx, store, tenantID, customerID, maxMeter, decimal.NewFromInt(50), nil)
		ingest(t, ctx, store, tenantID, customerID, maxMeter, decimal.NewFromInt(7), nil)

		for i := 0; i < 3; i++ {
			ingest(t, ctx, store, tenantID, customerID, cntMeter, decimal.NewFromInt(99), nil)
		}

		// 'last' is the latest event IN the period, not the largest.
		ingestAt(t, ctx, store, tenantID, customerID, lastMeter, decimal.NewFromInt(111), nil, base.Add(-30*time.Minute))
		ingestAt(t, ctx, store, tenantID, customerID, lastMeter, decimal.NewFromInt(4), nil, base.Add(-10*time.Minute))

		got, err := store.AggregateForBillingPeriodByAgg(ctx, tenantID, customerID, map[string]string{
			sumMeter:   "sum",
			maxMeter:   "max",
			cntMeter:   "count",
			lastMeter:  "last",
			emptyMeter: "sum",
		}, from, to)
		if err != nil {
			t.Fatalf("aggregate: %v", err)
		}

		want := map[string]decimal.Decimal{
			sumMeter:  decimal.NewFromInt(30),
			maxMeter:  decimal.NewFromInt(50),
			cntMeter:  decimal.NewFromInt(3),
			lastMeter: decimal.NewFromInt(4),
		}
		assertTotals(t, got, want)

		// A meter with no events is ABSENT, not zero — the billing engine
		// treats presence as "this meter has a billable line".
		if _, present := got[emptyMeter]; present {
			t.Errorf("meter with no events present in totals: %v", got[emptyMeter])
		}
	})

	// #1193: corrections larger than the usage leave a total below zero. The
	// store returns it as it is, so the billing engine can bill it 0 and
	// record it; it used to drop it, which hid it. A total that nets to
	// exactly zero stays absent, like a meter with no events.
	t.Run("a total below zero is returned, a zero total is absent", func(t *testing.T) {
		tenantID := testutil.CreateTestTenant(t, db, "Agg Below Zero")
		customerID := insertTestCustomer(t, db, tenantID, "cus_below")
		negMeter := insertTestMeter(t, db, tenantID, "mtr_neg", "k_neg")
		zeroMeter := insertTestMeter(t, db, tenantID, "mtr_zero", "k_zero")

		ingest(t, ctx, store, tenantID, customerID, negMeter, decimal.NewFromInt(3), nil)
		ingest(t, ctx, store, tenantID, customerID, negMeter, decimal.NewFromInt(-10), nil)
		ingest(t, ctx, store, tenantID, customerID, zeroMeter, decimal.NewFromInt(5), nil)
		ingest(t, ctx, store, tenantID, customerID, zeroMeter, decimal.NewFromInt(-5), nil)

		got, err := store.AggregateForBillingPeriodByAgg(ctx, tenantID, customerID,
			map[string]string{negMeter: "sum", zeroMeter: "sum"}, from, to)
		if err != nil {
			t.Fatalf("aggregate: %v", err)
		}
		assertTotals(t, got, map[string]decimal.Decimal{negMeter: decimal.NewFromInt(-7)})
		if v, present := got[zeroMeter]; present {
			t.Errorf("meter netting to zero present in totals: %v", v)
		}
	})

	t.Run("events outside the period are excluded", func(t *testing.T) {
		tenantID := testutil.CreateTestTenant(t, db, "Agg Window")
		customerID := insertTestCustomer(t, db, tenantID, "cus_window")
		meterID := insertTestMeter(t, db, tenantID, "mtr_window", "k_window")

		// The window sits wholly in the past so BOTH bounds can be probed —
		// the service rejects future-dated ingest, so an "after to" event has
		// to still be before now.
		winFrom := base.Add(-3 * time.Hour)
		winTo := base.Add(-1 * time.Hour)

		ingestAt(t, ctx, store, tenantID, customerID, meterID, decimal.NewFromInt(1000), nil, winFrom.Add(-1*time.Hour))
		ingestAt(t, ctx, store, tenantID, customerID, meterID, decimal.NewFromInt(7), nil, winFrom.Add(30*time.Minute))
		ingestAt(t, ctx, store, tenantID, customerID, meterID, decimal.NewFromInt(2000), nil, winTo.Add(30*time.Minute))

		got, err := store.AggregateForBillingPeriodByAgg(ctx, tenantID, customerID,
			map[string]string{meterID: "sum"}, winFrom, winTo)
		if err != nil {
			t.Fatalf("aggregate: %v", err)
		}
		assertTotals(t, got, map[string]decimal.Decimal{meterID: decimal.NewFromInt(7)})
	})

	// The negative control for the tenant_id predicate. Two tenants each with
	// their own customer, meter and events: neither may see the other's rows,
	// and asking for a meter that belongs to the other tenant must return
	// nothing rather than that tenant's total.
	t.Run("another tenant's events never appear", func(t *testing.T) {
		tenantA := testutil.CreateTestTenant(t, db, "Agg Tenant A")
		custA := insertTestCustomer(t, db, tenantA, "cus_a")
		meterA := insertTestMeter(t, db, tenantA, "mtr_a", "k_a")

		tenantB := testutil.CreateTestTenant(t, db, "Agg Tenant B")
		custB := insertTestCustomer(t, db, tenantB, "cus_b")
		meterB := insertTestMeter(t, db, tenantB, "mtr_b", "k_b")

		ingest(t, ctx, store, tenantA, custA, meterA, decimal.NewFromInt(11), nil)
		ingest(t, ctx, store, tenantB, custB, meterB, decimal.NewFromInt(22), nil)

		gotA, err := store.AggregateForBillingPeriodByAgg(ctx, tenantA, custA,
			map[string]string{meterA: "sum"}, from, to)
		if err != nil {
			t.Fatalf("aggregate A: %v", err)
		}
		assertTotals(t, gotA, map[string]decimal.Decimal{meterA: decimal.NewFromInt(11)})

		gotB, err := store.AggregateForBillingPeriodByAgg(ctx, tenantB, custB,
			map[string]string{meterB: "sum"}, from, to)
		if err != nil {
			t.Fatalf("aggregate B: %v", err)
		}
		assertTotals(t, gotB, map[string]decimal.Decimal{meterB: decimal.NewFromInt(22)})

		// Tenant A asking for tenant B's meter and customer: empty, never 22.
		crossed, err := store.AggregateForBillingPeriodByAgg(ctx, tenantA, custB,
			map[string]string{meterB: "sum"}, from, to)
		if err != nil {
			t.Fatalf("aggregate crossed: %v", err)
		}
		if len(crossed) != 0 {
			t.Errorf("cross-tenant aggregate returned %v, want empty", crossed)
		}
	})
}

func assertTotals(t *testing.T, got, want map[string]decimal.Decimal) {
	t.Helper()
	for meterID, wantVal := range want {
		gotVal, ok := got[meterID]
		if !ok {
			t.Errorf("meter %s missing from totals (got %v)", meterID, got)
			continue
		}
		if !gotVal.Equal(wantVal) {
			t.Errorf("meter %s = %s, want %s", meterID, gotVal, wantVal)
		}
	}
}
