package billing

import (
	"math"

	"github.com/gethardcount/hardcount/internal/domain"
)

// The engine's money sums and products are checked against int64: a wrapped
// value would bill, credit or show a wrong amount. Each returns
// domain.ErrAmountOverflow instead. On an invoice path that refuses the
// invoice (nothing is written; a close is retried, ADR-119); on a read path
// it is the read's error. Inside int64 they return what the plain operators
// did, so no amount that fitted changes.

// addCents adds two cent amounts of any sign.
func addCents(a, b int64) (int64, error) {
	return domain.SumCents(a, b)
}

// subCents is a − b for cent amounts of any sign.
func subCents(a, b int64) (int64, error) {
	if b == math.MinInt64 {
		if a >= 0 {
			return 0, domain.ErrAmountOverflow
		}
		return a - b, nil
	}
	return addCents(a, -b)
}
