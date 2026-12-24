package testutil

import (
	"context"
	"database/sql"

	"github.com/gethardcount/hardcount/internal/domain"
)

// invoiceCreator is the part of invoice.PostgresStore that CreateInvoice
// needs. The type is not named here because the invoice package's own tests
// import testutil.
type invoiceCreator interface {
	CreateWithLineItems(ctx context.Context, tenantID string, inv domain.Invoice, items []domain.InvoiceLineItem, number func(tx *sql.Tx) (string, error), afterInsert func(tx *sql.Tx, inv domain.Invoice) error) (domain.Invoice, error)
}

// CreateInvoice stores an invoice and its lines as given, in any status, with
// the number inv carries and no audit row.
func CreateInvoice(ctx context.Context, store invoiceCreator, tenantID string, inv domain.Invoice, items []domain.InvoiceLineItem) (domain.Invoice, error) {
	return store.CreateWithLineItems(ctx, tenantID, inv, items, nil, nil)
}
