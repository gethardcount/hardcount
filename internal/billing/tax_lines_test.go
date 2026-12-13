package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/tax"
)

// TestTaxRequestLines_OneLinePerLineInOrder: each line becomes one request
// line in its own position, a zero line included, so the provider's result
// lines map back by position.
func TestTaxRequestLines_OneLinePerLineInOrder(t *testing.T) {
	lines := []domain.InvoiceLineItem{
		{AmountCents: 1000, Quantity: 1, TaxCode: "txcd_a"},
		{AmountCents: 0, Quantity: 2},
		{AmountCents: 2500, Quantity: 1},
	}
	req, err := taxRequestLines(lines)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(req) != len(lines) {
		t.Fatalf("got %d request lines, want %d", len(req), len(lines))
	}
	for i, li := range lines {
		want := tax.RequestLine{Ref: fmt.Sprintf("line_%d", i), AmountCents: li.AmountCents, Quantity: li.Quantity, TaxCode: li.TaxCode}
		if req[i] != want {
			t.Errorf("request line %d = %+v, want %+v", i, req[i], want)
		}
	}
}

// countingProvider is stubProvider, counting the calculations it is asked
// for.
type countingProvider struct {
	stubProvider
	calls int
}

func (p *countingProvider) Calculate(ctx context.Context, req tax.Request) (*tax.Result, error) {
	p.calls++
	return p.stubProvider.Calculate(ctx, req)
}

// TestApplyTax_LineBelowZeroRefusedBeforeTheProvider: a line below zero is a
// 409 naming it, with what the operator can do, and no provider is asked.
// Both providers refuse such a line, with an error the operator cannot act
// on. The lines are a proration pair as releases before v0.11.0 stored it.
func TestApplyTax_LineBelowZeroRefusedBeforeTheProvider(t *testing.T) {
	provider := &countingProvider{}
	e := &Engine{
		settings:     &taxSettings{provider: "stripe_tax", rateBP: 1000, name: "Sales Tax"},
		taxProviders: stubResolver(provider),
	}
	lines := []domain.InvoiceLineItem{
		{Description: "Unused time on Starter", AmountCents: -1200, Quantity: 1},
		{Description: "Remaining time on Pro", AmountCents: 3000, Quantity: 1},
	}

	_, err := e.taxLines(context.Background(), "t1", "cus_1", "USD", 1800, lines)
	if !errors.Is(err, errs.ErrInvalidState) || !strings.Contains(err.Error(), `Line 1 of this invoice ("Unused time on Starter") is below zero`) {
		t.Fatalf("err = %v, want an invalid-state error naming line 1", err)
	}
	if provider.calls != 0 {
		t.Errorf("the provider was asked %d times, want none", provider.calls)
	}
}
