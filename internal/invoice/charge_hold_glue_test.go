package invoice_test

import (
	"context"

	"github.com/gethardcount/hardcount/internal/domain"
)

// The seams the charge-hold tests in this package reach production through.
// The only test file here written against the API's current shape.

// collectCharger counts the charges Collect makes, and keeps the charge
// counter of the last invoice it was given: the counter the charge's key is
// built from.
type collectCharger struct {
	calls   int
	lastSeq int64
}

func (c *collectCharger) ChargeInvoiceNow(_ context.Context, _ string, inv domain.Invoice, _ domain.ChargeHold, _, _ string) (domain.Invoice, error) {
	c.calls++
	c.lastSeq = inv.ChargeAttemptSeq
	return inv, nil
}
