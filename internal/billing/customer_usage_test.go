package billing

import (
	"testing"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
)

// ratedRows shows a priced bucket at its price's rate, not amount ÷
// quantity: 1,750 units at 0.0015 bill 2.625, rounded to 3 cents, which
// would read 0.0017142857….
func TestRatedRows_ShowsThePriceRate(t *testing.T) {
	rate := decimal.RequireFromString("0.0015")
	rows := ratedRows([]ratedBucket{{
		w:      meterWindow{planID: "pln_1", meter: domain.Meter{ID: "mtr_1"}},
		agg:    domain.ClaimedUsage{Quantity: decimal.NewFromInt(1750)},
		priced: true,
		price:  domain.PlanPrice{ID: "prc_1", PriceShape: domain.PriceShape{UnitAmountCents: rate}},
		amount: 3,
	}})
	if len(rows) != 1 || rows[0].AmountCents != 3 || !rows[0].UnitAmountDecimal.Equal(rate) {
		t.Fatalf("rows %+v, want one row of 3 cents at %s", rows, rate)
	}
}
