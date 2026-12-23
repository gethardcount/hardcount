package testutil

import (
	"context"

	"github.com/gethardcount/hardcount/internal/domain"
)

// UntaxedTopups prices a top-up as an account that charges no tax does: the
// line as sent and tax 0. It writes no calculation row, as an
// engine with no calculation store. Tests whose subject is not the tax wire
// it with invoice.Service.SetTopupTaxer.
type UntaxedTopups struct{}

func (UntaxedTopups) TaxTopup(_ context.Context, _, _, _ string, line domain.InvoiceLineItem) (domain.TopupTax, error) {
	line.TotalAmountCents = line.AmountCents
	return domain.TopupTax{
		Line:          line,
		SubtotalCents: line.AmountCents,
	}, nil
}
