package pricing_test

import (
	"context"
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

// PlanPricesFrom reads, in one snapshot, the prices in force at the pin and
// each from_now version after it and before until. A next_period version
// written after the pin is in no part of the period, also beside a from_now
// one (the part rule: valid_from <= pin, or from_now and valid_from <= the
// part's start). The versions are written with SQL, each on a chosen day: a
// write dates its version by the database's clock.
//
// Mutations: drop "v.from_now" from the second branch, and the next_period
// edit prices the period from the 2nd; make "< until" "<=", and the version
// at until is read.
func TestPostgresStore_PlanPricesFrom(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := pricing.NewPostgresStore(db)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Prices from pin")

	var meters []string
	for _, ev := range []string{"m1", "m2", "m3"} {
		m, err := store.CreateMeter(ctx, tenantID, domain.Meter{EventName: ev, Name: ev, Unit: "units"}, nil)
		if err != nil {
			t.Fatalf("meter: %v", err)
		}
		meters = append(meters, m.ID)
	}
	m1, m2, m3 := meters[0], meters[1], meters[2]
	cents := func(n int64) domain.PriceShape { return domain.PriceShape{UnitAmountCents: decimal.NewFromInt(n)} }
	plan, prices, err := store.CreatePlanWithPrices(ctx, tenantID, domain.Plan{
		Code: "pfp", Name: "pfp", Currency: "USD", Status: domain.PlanActive,
	}, []pricing.PriceChange{
		{Op: pricing.PriceAdd, MeterID: m1, Shape: cents(1)},
		{Op: pricing.PriceAdd, MeterID: m1, Match: map[string]string{"model": "x"}, Shape: cents(4)},
		{Op: pricing.PriceAdd, MeterID: m2, Shape: cents(6)},
	}, nil)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	all, x, other := prices[0].ID, prices[1].ID, prices[2].ID

	pin := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	day := func(d int) time.Time { return pin.AddDate(0, 0, d-1) }
	until := day(10)
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	n := 0
	version := func(priceID string, at time.Time, fromNow bool, rate string) {
		t.Helper()
		n++
		var unit any
		if rate != "" {
			unit = rate
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO plan_price_versions (id, tenant_id, price_id, valid_from, removed, unit_amount_cents, from_now)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, fmt.Sprintf("hc_ppv_pfp%d", n), tenantID, priceID, at, rate == "", unit, fromNow); err != nil {
			t.Fatalf("version: %v", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO plan_prices (id, tenant_id, plan_id, meter_id, dimension_match) VALUES ('hc_prc_pfp3', $1, $2, $3, '{}')`, tenantID, plan.ID, m3); err != nil {
		t.Fatal(err)
	}
	version(other, pin.Add(-24*time.Hour), true, "7") // from_now before the pin: the pin's version
	version(all, day(2), false, "5")                  // next_period: in no part of this period
	version(all, day(3), true, "3")
	version(x, day(4), true, "") // a from_now removal
	version("hc_prc_pfp3", day(5), true, "2")
	version(all, until, true, "9") // at until: after the span
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	pp, err := store.PlanPricesFrom(ctx, tenantID, plan.ID, pin, until)
	if err != nil {
		t.Fatalf("PlanPricesFrom: %v", err)
	}
	show := func(ps []domain.PlanPrice) []string {
		var out []string
		for _, p := range ps {
			out = append(out, p.ID+"@"+p.UnitAmountCents.String())
		}
		return out
	}
	if got, want := show(pp.AtPin), []string{x + "@4", all + "@1", other + "@7"}; !slices.Equal(got, want) {
		t.Errorf("at the pin = %v, want %v (claim order)", got, want)
	}
	var fromNow []string
	for _, v := range pp.FromNow {
		fromNow = append(fromNow, fmt.Sprintf("%s@%s removed=%v %s", v.ID, v.UnitAmountCents, v.Removed, v.ValidFrom.UTC().Format("Jan 2")))
	}
	if want := []string{all + "@3 removed=false Jun 3", x + "@0 removed=true Jun 4", "hc_prc_pfp3@2 removed=false Jun 5"}; !slices.Equal(fromNow, want) {
		t.Fatalf("from_now versions = %v, want %v", fromNow, want)
	}
	// Each version names its own row: an invoice bills one line per version.
	seen := map[string]bool{}
	for _, p := range append(slices.Clone(pp.AtPin), pp.FromNow[0].PlanPrice, pp.FromNow[2].PlanPrice) {
		if p.VersionID == "" || seen[p.VersionID] {
			t.Errorf("price %s has version id %q, want its own", p.ID, p.VersionID)
		}
		seen[p.VersionID] = true
	}
	for _, tc := range []struct {
		at   time.Time
		want []string
	}{
		{day(2), []string{x + "@4", all + "@1"}},
		{day(3), []string{x + "@4", all + "@3"}},
		{day(4), []string{all + "@3"}},
	} {
		if got := show(pp.PricesAt(m1, tc.at)); !slices.Equal(got, tc.want) {
			t.Errorf("m1 at %s = %v, want %v", tc.at.Format("Jan 2"), got, tc.want)
		}
	}
	if got, want := pp.Meters(), slices.Sorted(slices.Values([]string{m1, m2, m3})); !slices.Equal(got, want) {
		t.Errorf("meters = %v, want %v", got, want)
	}

	atPin, err := store.PlanPricesFrom(ctx, tenantID, plan.ID, pin, pin)
	if err != nil {
		t.Fatalf("PlanPricesFrom with until at the pin: %v", err)
	}
	if len(atPin.FromNow) != 0 || !slices.Equal(show(atPin.AtPin), show(pp.AtPin)) {
		t.Errorf("until at the pin = %+v, want the pin's prices alone", atPin)
	}
}
