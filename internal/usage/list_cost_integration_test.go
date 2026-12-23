package usage_test

import (
	"context"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
)

// SaveListCostTx writes the list's rate only while the cost is as the caller
// read it. Each case has the cost as read and the cost as it is now:
// cost(rate, the rate the list last wrote), "-" when the list wrote none.
// nil is no cost.
func TestSaveListCostTx_WritesOnlyACostAsRead(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := usage.NewPostgresStore(db)
	ctx := postgres.WithLivemode(context.Background(), false)
	d := decimal.RequireFromString
	cost := func(rate, last string) *domain.ProviderCostRate {
		c := &domain.ProviderCostRate{Provider: "anthropic", Model: "m", TokenType: "input", UnitCostCents: d(rate)}
		if last != "-" {
			c.ListUnitCostCents = decimal.NewNullDecimal(d(last))
		}
		return c
	}
	for _, tc := range []struct {
		name      string
		read, now *domain.ProviderCostRate
		wrote     bool
	}{
		{"a missing cost is added", nil, nil, true},
		{"missing when read, saved since", nil, cost("0.002", "-"), false},
		{"the list's own older rate is replaced", cost("0.0001", "0.0001"), cost("0.0001", "0.0001"), true},
		{"the list's own when read, edited since", cost("0.0001", "0.0001"), cost("0.002", "0.0001"), false},
		{"the list's own when read, deleted since", cost("0.0001", "0.0001"), nil, false},
		{"typed at the list's rate, never written, is recorded", cost("0.001", "-"), cost("0.001", "-"), true},
		{"typed at the list's rate over an older one is recorded", cost("0.001", "0.0001"), cost("0.001", "0.0001"), true},
		{"typed at the list's rate when read, recorded since", cost("0.001", "-"), cost("0.001", "0.001"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tenantID := testutil.CreateTestTenant(t, db, "list cost")
			tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
			if err != nil {
				t.Fatal(err)
			}
			defer postgres.Rollback(tx)
			if tc.now != nil {
				if _, err := tx.ExecContext(ctx, `INSERT INTO provider_cost_rates (tenant_id, provider, model, token_type, unit_cost_cents, currency, list_unit_cost_cents)
					VALUES ($1, 'anthropic', 'm', 'input', $2, 'USD', $3)`, tenantID, tc.now.UnitCostCents, tc.now.ListUnitCostCents); err != nil {
					t.Fatal(err)
				}
			}
			_, wrote, err := store.SaveListCostTx(ctx, tx, tenantID, *cost("0.001", "-"), tc.read)
			if err != nil || wrote != tc.wrote {
				t.Fatalf("wrote %v, %v; want %v", wrote, err, tc.wrote)
			}
			want := tc.now
			if tc.wrote {
				want = cost("0.001", "0.001")
			}
			after, err := store.ProviderCostRatesTx(ctx, tx)
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case want == nil && len(after) != 0:
				t.Errorf("costs after = %+v, want none", after)
			case want == nil:
			case len(after) != 1 || !after[0].UnitCostCents.Equal(want.UnitCostCents) || after[0].ListUnitCostCents.Valid != want.ListUnitCostCents.Valid ||
				!after[0].ListUnitCostCents.Decimal.Equal(want.ListUnitCostCents.Decimal):
				t.Errorf("costs after = %+v, want %s last written %v", after, want.UnitCostCents, want.ListUnitCostCents)
			}
		})
	}
}
