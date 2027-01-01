package billing

import (
	"github.com/shopspring/decimal"
)

// unpricedUsage is the usage, by meter ID, that one invoice leaves out because
// no price of the plan takes it. The invoice is sent without it (ADR-096).
//
// noteLeftOut logs it and adds it here. The caller calls record once its
// transaction has committed, so a close that rolls back and runs again does
// not count it twice.
type unpricedUsage map[string]decimal.Decimal

func (u unpricedUsage) add(meterID string, qty decimal.Decimal) {
	u[meterID] = u[meterID].Add(qty)
}

// record adds the usage to the unpriced counter. livemode is the mode of the
// invoice.
func (u unpricedUsage) record(livemode bool) {
	for _, qty := range u {
		recordUsageUnpriced(livemode, qty.InexactFloat64())
	}
}
