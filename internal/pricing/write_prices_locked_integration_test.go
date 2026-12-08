package pricing_test

import (
	"testing"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
)

// The writes of one WritePricesLockedTx call apply from one instant: on a
// used plan every new version takes the same valid_from, so no invoice
// period sees part of the change; on a never-used plan each write replaces
// its versions with one from '-infinity'. Each price comes back as the
// version just written.
func TestWritePricesLockedTx_OneInstantPerCall(t *testing.T) {
	f := newPricingFixture(t, "One instant per call")
	m := f.seedMeter(t, "tokens")
	svc := pricing.NewService(f.store)
	at := func(model string, cents int64) pricing.PriceInput {
		return pricing.PriceInput{MeterID: m.ID, DimensionMatch: map[string]string{"model": model}, PriceShape: domain.PriceShape{UnitAmountCents: decimal.NewFromInt(cents)}}
	}
	plan, prices, err := svc.CreatePlan(f.ctx, f.tenantID, pricing.CreatePlanInput{Code: "pro", Name: "Pro", Currency: "USD", Prices: []pricing.PriceInput{at("a", 1), at("b", 1)}})
	if err != nil {
		t.Fatal(err)
	}
	// write edits the two prices and adds one for newModel, in one call.
	write := func(cents int64, newModel string) []string {
		t.Helper()
		tx, err := f.db.BeginTx(f.ctx, postgres.TxTenant, f.tenantID)
		if err != nil {
			t.Fatal(err)
		}
		defer postgres.Rollback(tx)
		if _, err := svc.LockPlanTx(f.ctx, tx, plan.ID); err != nil {
			t.Fatal(err)
		}
		saved, err := svc.WritePricesLockedTx(f.ctx, tx, f.tenantID, plan.ID, []domain.PlanPrice{
			{ID: prices[0].ID, PriceShape: domain.PriceShape{UnitAmountCents: decimal.NewFromInt(cents)}},
			{ID: prices[1].ID, PriceShape: domain.PriceShape{UnitAmountCents: decimal.NewFromInt(cents)}},
			{MeterID: m.ID, DimensionMatch: map[string]string{"model": newModel}, PriceShape: domain.PriceShape{UnitAmountCents: decimal.NewFromInt(cents)}},
		}, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range saved {
			var newest string
			if err := tx.QueryRowContext(f.ctx, `SELECT id FROM plan_price_versions WHERE price_id = $1 ORDER BY valid_from DESC LIMIT 1`, p.ID).Scan(&newest); err != nil {
				t.Fatal(err)
			}
			if p.VersionID != newest {
				t.Errorf("price %s came back as version %q, want the one written, %s", p.ID, p.VersionID, newest)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, p := range saved {
			ids = append(ids, p.ID)
		}
		return ids
	}
	// validFrom lists each price's newest valid_from, as text.
	validFrom := func(ids []string) map[string]bool {
		t.Helper()
		tx, err := f.db.BeginTx(f.ctx, postgres.TxTenant, f.tenantID)
		if err != nil {
			t.Fatal(err)
		}
		defer postgres.Rollback(tx)
		rows, err := tx.QueryContext(f.ctx, `SELECT max(valid_from)::text FROM plan_price_versions WHERE price_id = ANY($1) GROUP BY price_id`, ids)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		out := map[string]bool{}
		n := 0
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			out[v] = true
			n++
		}
		if n != len(ids) {
			t.Fatalf("versions for %d prices, want %d", n, len(ids))
		}
		return out
	}

	if got := validFrom(write(2, "c")); len(got) != 1 || !got["-infinity"] {
		t.Errorf("never-used plan: newest valid_from %v, want only -infinity", got)
	}

	// A canceled subscription on the plan makes it used (ADR-130 §5). Raw
	// SQL: this package has no subscription writer.
	tx, err := f.db.BeginTx(f.ctx, postgres.TxTenant, f.tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(f.ctx, `INSERT INTO customers (id, tenant_id, external_id, display_name, email)
		VALUES ('hc_cus_oneinstant', $1, 'oneinstant', 'One', '')`, f.tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(f.ctx, `INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, plan_id, status,
			canceled_at, current_billing_period_start, current_billing_period_end, next_billing_at)
		VALUES ('hc_sub_oneinstant', $1, 'oneinstant', 'One', 'hc_cus_oneinstant', $2, 'canceled',
			now(), now(), now() + interval '1 month', now() + interval '1 month')`, f.tenantID, plan.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := validFrom(write(3, "d")); len(got) != 1 || got["-infinity"] {
		t.Errorf("used plan: newest valid_from %v, want one instant shared by the three writes", got)
	}
}
