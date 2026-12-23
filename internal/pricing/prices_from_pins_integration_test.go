package pricing_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// PricesFromPins, ingest's one read of every open period's pins, answers
// each pin with its own plan's prices from that pin to its Until, in pin
// order, and says when it read them: the clock pins and events are
// compared with.
//
// Mutation: compare every pin's from_now versions with the first pin's
// bounds, and the third pin loses m3's from_now version.
func TestPostgresStore_PricesFromPinsAnswersEachPin(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := pricing.NewPostgresStore(db)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Prices from pins")

	var meters []string
	for _, ev := range []string{"m1", "m2", "m3"} {
		m, err := store.CreateMeter(ctx, tenantID, domain.Meter{EventName: ev, Name: ev, Unit: "units"}, nil)
		if err != nil {
			t.Fatalf("meter: %v", err)
		}
		meters = append(meters, m.ID)
	}
	m1, m2, m3 := meters[0], meters[1], meters[2]
	perUnit := domain.PriceShape{UnitAmountCents: decimal.NewFromInt(1)}
	plan, prices, err := store.CreatePlanWithPrices(ctx, tenantID, domain.Plan{
		Code: "mpa", Name: "mpa", Currency: "USD", Status: domain.PlanActive,
	}, []pricing.PriceChange{
		{Op: pricing.PriceAdd, MeterID: m1, Shape: perUnit},
		{Op: pricing.PriceAdd, MeterID: m1, Match: map[string]string{"model": "x", "tier": "1"}, Shape: perUnit},
		{Op: pricing.PriceAdd, MeterID: m2, Shape: perUnit},
	}, nil)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}

	// From t1, m2's price is removed for the next period, and m3 is priced
	// from now.
	t1 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID) // test mode: the rows' livemode
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO plan_prices (id, tenant_id, plan_id, meter_id, dimension_match) VALUES ('hc_prc_mpa3', $1, $2, $3, '{}')`, tenantID, plan.ID, m3)
	exec(`INSERT INTO plan_price_versions (id, tenant_id, price_id, valid_from, removed) VALUES ('hc_ppv_mpa2', $1, $2, $3, true)`, tenantID, prices[2].ID, t1)
	exec(`INSERT INTO plan_price_versions (id, tenant_id, price_id, valid_from, unit_amount_cents, from_now) VALUES ('hc_ppv_mpa3', $1, 'hc_prc_mpa3', $2, 1, true)`, tenantID, t1)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	pins := []pricing.PlanPin{
		{PlanID: plan.ID, At: t1.Add(-time.Hour)},
		{PlanID: plan.ID, At: t1},
		{PlanID: plan.ID, At: t1.Add(-time.Hour), Until: t1.Add(time.Hour)},
		{PlanID: "hc_pln_none", At: t1},
	}
	m1x := m1 + `{"model":"x","tier":"1"}`
	// Each pin's prices at the pin, then its from_now versions.
	want := [][2][]string{
		{{m1 + "{}", m1x, m2 + "{}"}, nil},
		{{m1 + "{}", m1x, m3 + "{}"}, nil},
		{{m1 + "{}", m1x, m2 + "{}"}, {m3 + "{}"}},
		{nil, nil},
	}
	before := time.Now()
	got, err := store.PricesFromPins(ctx, tenantID, pins)
	if err != nil {
		t.Fatalf("PricesFromPins: %v", err)
	}
	// The database's clock, within a minute of this one.
	if d := got.ReadAt.Sub(before); d < -time.Minute || d > time.Minute {
		t.Errorf("read at %v, want about %v", got.ReadAt, before)
	}
	if len(got.Prices) != len(pins) {
		t.Fatalf("answers = %d, want %d", len(got.Prices), len(pins))
	}
	key := func(p domain.PlanPrice) string {
		b, err := json.Marshal(p.DimensionMatch)
		if err != nil {
			t.Fatal(err)
		}
		return p.MeterID + string(b)
	}
	for i, pin := range pins {
		var atPin, fromNow []string
		for _, p := range got.Prices[i].AtPin {
			atPin = append(atPin, key(p))
		}
		for _, v := range got.Prices[i].FromNow {
			fromNow = append(fromNow, key(v.PlanPrice))
		}
		slices.Sort(atPin)
		slices.Sort(want[i][0])
		if g, w := fmt.Sprint(atPin, fromNow), fmt.Sprint(want[i][0], want[i][1]); g != w {
			t.Errorf("pin %d %+v: %s, want %s", i, pin, g, w)
		}
	}
}

// LatestFromNowTx, the period close's proof (billing proveFromNowTx), waits
// for a price write in progress and then reads its version: its FOR KEY
// SHARE on the plan conflicts with the writer's FOR UPDATE (LockPlanTx).
// While it holds the lock, the next writer waits. A version at or after
// until is not counted: it prices none of the bill.
//
// Mutation: take the plan FOR SHARE in LockPlanTx, or drop the lock from
// LatestFromNowTx, and the proof reads without waiting. Count versions at
// until, and the last read answers the version.
func TestPostgresStore_LatestFromNowTxWaitsForAPriceWrite(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := pricing.NewPostgresStore(db)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Latest from now")
	m, err := store.CreateMeter(ctx, tenantID, domain.Meter{EventName: "m", Name: "m", Unit: "units"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan, prices, err := store.CreatePlanWithPrices(ctx, tenantID, domain.Plan{Code: "lfn", Name: "lfn", Currency: "USD", Status: domain.PlanActive},
		[]pricing.PriceChange{{Op: pricing.PriceAdd, MeterID: m.ID, Shape: domain.PriceShape{UnitAmountCents: decimal.NewFromInt(1)}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	until := at.AddDate(0, 1, 0)
	if got, err := store.LatestFromNow(ctx, tenantID, plan.ID, until); err != nil || !got.IsZero() {
		t.Fatalf("no from_now version: %v, %v, want the zero time", got, err)
	}

	// A writer holds the plan and saves a from_now version.
	writer, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(writer)
	if _, err := store.LockPlanTx(ctx, writer, plan.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.ExecContext(ctx, `INSERT INTO plan_price_versions (tenant_id, price_id, valid_from, unit_amount_cents, from_now) VALUES ($1, $2, $3, 3, true)`, tenantID, prices[0].ID, at); err != nil {
		t.Fatal(err)
	}

	// The proof waits on the plan's row; the writer commits once it does.
	proof, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(proof)
	type read struct {
		at  time.Time
		err error
	}
	done := make(chan read, 1)
	go func() {
		got, err := store.LatestFromNowTx(ctx, proof, plan.ID, until)
		done <- read{got, err}
	}()
	waiting := false
	for deadline := time.Now().Add(10 * time.Second); !waiting && time.Now().Before(deadline); {
		select {
		case r := <-done:
			t.Fatalf("the proof read %v (%v) while the write was open; want it to wait", r.at, r.err)
		case <-time.After(20 * time.Millisecond):
		}
		if err := db.Pool.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if !waiting {
		t.Fatal("the proof never waited on the plan's row")
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	if r := <-done; r.err != nil || !r.at.Equal(at) {
		t.Errorf("proof after the write: %v, %v, want the version it saved, %v", r.at, r.err, at)
	}

	// While the proof holds the plan, the next writer waits.
	next, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(next)
	if _, err := next.ExecContext(ctx, `SET LOCAL lock_timeout = '100ms'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LockPlanTx(ctx, next, plan.ID); err == nil {
		t.Errorf("a writer took the plan while the proof held it")
	}

	// A version at until is not before it.
	if got, err := store.LatestFromNow(ctx, tenantID, plan.ID, at); err != nil || !got.IsZero() {
		t.Errorf("until at the version: %v, %v, want the zero time", got, err)
	}
}
