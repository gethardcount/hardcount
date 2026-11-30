package billing

import (
	"github.com/shopspring/decimal"
)

// unpricedUsage is the quantity per meter id that one invoice decision left
// unpriced: usage that matches no price of its subscription's plan (ADR-096
// amendment). The invoice is built and sent without it, as other billing
// systems do (Lago bills it at a $0 default, Metronome and Orb leave it off).
// It is never silent:
//   - each invoice builder (buildLineItems for the period close,
//     buildCancelLineItems for a cancel's final invoice) logs a WARN and adds
//     the quantity here, in rate.go;
//   - the caller records it to hardcount_usage_unpriced_quantity_total once
//     the decision is final, so a period close that rolls back and is
//     retried does not count twice.
type unpricedUsage map[string]decimal.Decimal

func (u unpricedUsage) add(meterID string, qty decimal.Decimal) {
	u[meterID] = u[meterID].Add(qty)
}

// record adds each meter's quantity to the counter, labeled with the mode
// (live or test) the invoice was built in, which the caller reads off ctx. The
// counter is an operator signal (float, reset on restart), never a billing
// record.
func (u unpricedUsage) record(live bool) {
	for _, qty := range u {
		recordUsageUnpriced(live, qty.InexactFloat64())
	}
}
