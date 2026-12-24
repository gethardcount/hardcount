package billing

import (
	"context"
	"reflect"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/tax"
)

// committingProvider commits with a transaction and its lines.
type committingProvider struct {
	recordingProvider
	result tax.CommitResult
}

func (p *committingProvider) Commit(context.Context, string, string) (tax.CommitResult, error) {
	return p.result, nil
}

// The commit stores the transaction's lines with its id, for the split of
// the invoice's credit notes.
func TestCommitTax_StoresTheTransactionsLines(t *testing.T) {
	lines := []domain.TaxTransactionLine{{ID: "tax_li_a", Ref: "line_0", AmountCents: 1000, TaxCents: 89}}
	invoices := &mockInvoices{invoices: []domain.Invoice{{ID: "inv_1", TenantID: "t1"}}}
	e := wireBaseTax(&Engine{
		settings:     &taxSettings{provider: "stripe_tax"},
		taxProviders: stubResolver(&committingProvider{result: tax.CommitResult{TransactionID: "tax_1", Lines: lines}}),
		invoices:     invoices, clock: clock.Real(),
	})
	if err := e.CommitTax(context.Background(), "t1", "inv_1", "taxcalc_1"); err != nil {
		t.Fatalf("CommitTax: %v", err)
	}
	if invoices.invoices[0].TaxTransactionID != "tax_1" || !reflect.DeepEqual(invoices.taxLines["inv_1"], lines) {
		t.Errorf("stored %q with %+v, want tax_1 with %+v", invoices.invoices[0].TaxTransactionID, invoices.taxLines["inv_1"], lines)
	}
}
