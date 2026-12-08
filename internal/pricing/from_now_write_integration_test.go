package pricing_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// A from_now write on a used plan saves its version from_now and answers
// from_now. A write that leaves a price in force (an add, an edit, an add
// again) is checked against every price an active subscription has in force
// in its running period, a price waiting to be removed included. A from_now
// removal ends a price waiting to be removed, until no subscription has it
// in force; a from_now edit of one is not found. A price counts when it is
// in force at any instant from a subscription's pin to now. A plan no one
// has used takes a from_now write at once, as any write.
//
// Mutations: drop "v.from_now OR" from inForceTx, and the second from_now
// removal of a is allowed; skip the inForce read in addIdentityTx, and the
// from_now add of eu is allowed; drop the from_now edit's checkAdd, and the
// first from_now edit of eu is allowed; read the subscriptions at their pin
// only, and the from_now add tying with lx is allowed.
func TestPostgresStore_FromNowWrite(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := pricing.NewPostgresStore(db)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "From now write")
	m, err := store.CreateMeter(ctx, tenantID, domain.Meter{EventName: "tokens", Name: "tokens", Unit: "tokens"})
	if err != nil {
		t.Fatal(err)
	}
	cents := func(n int64) domain.PriceShape { return domain.PriceShape{UnitAmountCents: decimal.NewFromInt(n)} }
	model := func(v string) map[string]string { return map[string]string{"model": v} }
	eu := map[string]string{"region": "eu"}                // ties with model a: one label each, both take {model: a, region: eu}
	cUS := map[string]string{"model": "c", "region": "us"} // two labels: it ties with neither
	plan, prices, err := store.CreatePlanWithPrices(ctx, tenantID, domain.Plan{Code: "fnw", Name: "fnw", Currency: "USD", Status: domain.PlanActive},
		[]pricing.PriceChange{
			{Op: pricing.PriceAdd, MeterID: m.ID, Match: model("a"), Shape: cents(1)},
			{Op: pricing.PriceAdd, MeterID: m.ID, Match: cUS, Shape: cents(2)},
		})
	if err != nil {
		t.Fatal(err)
	}
	a, c := prices[0].ID, prices[1].ID

	// One active subscription, five days into its period.
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	now := time.Now()
	if _, err := tx.ExecContext(ctx, `INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('hc_cus_fnw', $1, 'fnw', 'fnw')`, tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, plan_id, status,
			started_at, current_billing_period_start, current_billing_period_end, next_billing_at)
		VALUES ('hc_sub_fnw', $1, 'fnw', 'fnw', 'hc_cus_fnw', $2, 'active', $3, $4, $5, $5)`,
		tenantID, plan.ID, now.AddDate(0, -2, 0), now.AddDate(0, 0, -5), now.AddDate(0, 0, 25)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	write := func(ch pricing.PriceChange, fromNow bool) (pricing.PriceWrite, error) {
		t.Helper()
		return store.WritePrice(ctx, tenantID, plan.ID, ch, fromNow, nil)
	}
	wantCode := func(step string, err error, code string) {
		t.Helper()
		if errs.Code(err) != code {
			t.Fatalf("%s: %v, want %s", step, err, code)
		}
	}
	wantFromNow := func(step string, pw pricing.PriceWrite, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		read, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
		if err != nil {
			t.Fatal(err)
		}
		defer postgres.Rollback(read)
		var flagged bool
		if err := read.QueryRowContext(ctx, `SELECT from_now FROM plan_price_versions WHERE id = $1`, pw.Price.VersionID).Scan(&flagged); err != nil {
			t.Fatal(err)
		}
		if pw.Effective != pricing.EffectiveFromNow || !flagged {
			t.Fatalf("%s: effective %s, from_now %v, want from_now on both", step, pw.Effective, flagged)
		}
	}

	if _, err := write(pricing.PriceChange{Op: pricing.PriceRemove, PriceID: a}, false); err != nil {
		t.Fatalf("remove a from the next period: %v", err)
	}
	_, err = write(pricing.PriceChange{Op: pricing.PriceAdd, MeterID: m.ID, Match: eu, Shape: cents(3)}, true)
	wantCode("a from_now add tying with a, waiting to be removed", err, errs.CodePriceConflict)
	added, err := write(pricing.PriceChange{Op: pricing.PriceAdd, MeterID: m.ID, Match: eu, Shape: cents(3)}, false)
	if err != nil || added.Effective != pricing.EffectiveNextPeriod {
		t.Fatalf("the same add from the next period: %v, %v, want next_period", added.Effective, err)
	}
	_, err = write(pricing.PriceChange{Op: pricing.PriceEdit, PriceID: added.Price.ID, Shape: cents(4)}, true)
	wantCode("a from_now edit of eu, waiting to be added, beside a", err, errs.CodePriceConflict)
	_, err = write(pricing.PriceChange{Op: pricing.PriceEdit, PriceID: a, Shape: cents(4)}, true)
	if !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("a from_now edit of a, waiting to be removed: %v, want not found", err)
	}

	pw, err := write(pricing.PriceChange{Op: pricing.PriceRemove, PriceID: a}, true)
	wantFromNow("a from_now removal of a, waiting to be removed", pw, err)
	if !pw.Removed || !pw.Before.UnitAmountCents.Equal(decimal.NewFromInt(1)) {
		t.Errorf("the removal's answer: removed %v, before %v, want true and the rate a still bills, 1", pw.Removed, pw.Before)
	}
	_, err = write(pricing.PriceChange{Op: pricing.PriceRemove, PriceID: a}, true)
	if !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("a from_now removal of a again, in force nowhere: %v, want not found", err)
	}
	pw, err = write(pricing.PriceChange{Op: pricing.PriceEdit, PriceID: added.Price.ID, Shape: cents(4)}, true)
	wantFromNow("the from_now edit of eu once a is gone", pw, err)

	if _, err := write(pricing.PriceChange{Op: pricing.PriceRemove, PriceID: c}, false); err != nil {
		t.Fatalf("remove c from the next period: %v", err)
	}
	pw, err = write(pricing.PriceChange{Op: pricing.PriceAdd, MeterID: m.ID, Match: cUS, Shape: cents(5)}, true)
	wantFromNow("a from_now add of c again, waiting to be removed", pw, err)
	if !pw.ReAdded || pw.Price.ID != c {
		t.Errorf("the add of c again: added back %v as %s, want c's own row, %s", pw.ReAdded, pw.Price.ID, c)
	}

	// A price added and removed after the pin counts too: a close that runs
	// late leaves the period start behind, and the next period's pin may
	// fall where the price is in force. Removed from now, it counts no more.
	lx := map[string]string{"model": "l", "region": "x"}
	lt := map[string]string{"model": "l", "tier": "t"} // ties with lx: two labels each
	late, err := write(pricing.PriceChange{Op: pricing.PriceAdd, MeterID: m.ID, Match: lx, Shape: cents(6)}, false)
	if err != nil {
		t.Fatalf("add lx from the next period: %v", err)
	}
	if _, err := write(pricing.PriceChange{Op: pricing.PriceRemove, PriceID: late.Price.ID}, false); err != nil {
		t.Fatalf("remove lx from the next period: %v", err)
	}
	_, err = write(pricing.PriceChange{Op: pricing.PriceAdd, MeterID: m.ID, Match: lt, Shape: cents(7)}, true)
	wantCode("a from_now add tying with lx, added and removed after the pin", err, errs.CodePriceConflict)
	pw, err = write(pricing.PriceChange{Op: pricing.PriceRemove, PriceID: late.Price.ID}, true)
	wantFromNow("a from_now removal of lx", pw, err)
	pw, err = write(pricing.PriceChange{Op: pricing.PriceAdd, MeterID: m.ID, Match: lt, Shape: cents(7)}, true)
	wantFromNow("the from_now add tying with lx once lx is removed from now", pw, err)

	fresh, _, err := store.CreatePlanWithPrices(ctx, tenantID, domain.Plan{Code: "fnw2", Name: "fnw2", Currency: "USD", Status: domain.PlanActive}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pw, err = store.WritePrice(ctx, tenantID, fresh.ID, pricing.PriceChange{Op: pricing.PriceAdd, MeterID: m.ID, Shape: cents(1)}, true, nil)
	if err != nil || pw.Effective != pricing.EffectiveNow {
		t.Errorf("a from_now add on a plan no one has used: %v, %v, want now", pw.Effective, err)
	}
}
