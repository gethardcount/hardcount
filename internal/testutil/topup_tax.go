package testutil

import (
	"context"
	"fmt"

	"github.com/gethardcount/hardcount/internal/domain"
)

// UntaxedTopups prices a top-up as an account that charges no tax does: the
// line as sent, tax 0 and status ok. It writes no calculation row, as an
// engine with no calculation store. Tests whose subject is not the tax wire
// it with invoice.Service.SetTopupTaxer.
type UntaxedTopups struct{}

func (UntaxedTopups) TaxTopup(_ context.Context, _, _, _ string, line domain.InvoiceLineItem) (domain.TopupTax, error) {
	line.TotalAmountCents = line.AmountCents
	return domain.TopupTax{
		Line:          line,
		SubtotalCents: line.AmountCents,
		TaxFacts:      domain.TaxFacts{TaxStatus: domain.InvoiceTaxOK},
	}, nil
}

// RetaxTopup is never reached: a top-up UntaxedTopups priced has no
// calculation, and an account that charges no tax needs none.
func (UntaxedTopups) RetaxTopup(_ context.Context, _, invoiceID string) (domain.Invoice, error) {
	return domain.Invoice{}, fmt.Errorf("testutil.UntaxedTopups: top-up %s asked to be taxed again on an account that charges tax", invoiceID)
}
