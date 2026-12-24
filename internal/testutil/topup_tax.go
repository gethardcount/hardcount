package testutil

import (
	"context"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// UntaxedTopups prices a top-up as an account that charges no tax does: the
// line as sent and tax 0. Like the engine, it writes the calculation row that
// the top-up's create links to the invoice. Tests whose subject is not the tax
// wire it with invoice.Service.SetTopupTaxer.
type UntaxedTopups struct{ DB *postgres.DB }

func (u UntaxedTopups) TaxTopup(ctx context.Context, tenantID, _, _ string, line domain.InvoiceLineItem) (domain.TopupTax, error) {
	tx, err := u.DB.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.TopupTax{}, err
	}
	defer postgres.Rollback(tx)
	var recordID string
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO tax_calculations (tenant_id, provider, request, response) VALUES ($1, 'none', '{}', '{}') RETURNING id`, tenantID,
	).Scan(&recordID); err != nil {
		return domain.TopupTax{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.TopupTax{}, err
	}
	line.TotalAmountCents = line.AmountCents
	return domain.TopupTax{
		Line:                line,
		SubtotalCents:       line.AmountCents,
		CalculationRecordID: recordID,
	}, nil
}
