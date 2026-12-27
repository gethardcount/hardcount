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

// SaveListCostTx adds a cost the account lacks and replaces the rate of one it
// has. Both times it records the rate as the one the list last wrote.
func TestSaveListCostTx_AddsThenReplaces(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := usage.NewPostgresStore(db)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "list cost")
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	for _, rate := range []string{"0.0001", "0.001"} {
		want := decimal.RequireFromString(rate)
		if _, err := store.SaveListCostTx(ctx, tx, tenantID, domain.ProviderCostRate{
			Provider: "anthropic", Model: "m", TokenType: "input", UnitCostCents: want,
		}); err != nil {
			t.Fatal(err)
		}
		after, err := store.ProviderCostRatesTx(ctx, tx)
		if err != nil {
			t.Fatal(err)
		}
		if len(after) != 1 || !after[0].UnitCostCents.Equal(want) || !after[0].ListUnitCostCents.Valid ||
			!after[0].ListUnitCostCents.Decimal.Equal(want) || after[0].Currency != "USD" {
			t.Errorf("costs after saving %s = %+v, want that one rate in USD, recorded as the list's", rate, after)
		}
	}
}
