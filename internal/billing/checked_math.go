package billing

import (
	"math"

	"github.com/gethardcount/hardcount/internal/domain"
)

// These functions add and subtract cents, and return domain.ErrAmountOverflow
// when the result does not fit in an int64. Go would wrap it, and the invoice
// or the balance would show a wrong amount. Use them for every sum of money in
// this package.

// addCents returns a + b.
func addCents(a, b int64) (int64, error) {
	return domain.SumCents(a, b)
}

// subCents returns a − b.
func subCents(a, b int64) (int64, error) {
	if b == math.MinInt64 {
		if a >= 0 {
			return 0, domain.ErrAmountOverflow
		}
		return a - b, nil
	}
	return addCents(a, -b)
}
