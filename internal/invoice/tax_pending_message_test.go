package invoice

import (
	"errors"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// The refusal of an invoice whose tax is not ok is a wrong state that says who
// acts next.
func TestRequireTaxOK_SaysWhoActsNext(t *testing.T) {
	for _, tc := range []struct {
		code  string
		tries int
		want  string
	}{
		{"provider_outage", 0, "automatic retry in progress"},
		{"provider_outage", domain.MaxTaxRetryAttempts, "retry tax manually"},
		{"", 0, "automatic retry in progress"},
		{"customer_data_invalid", 0, "operator action required (customer_data_invalid)"},
	} {
		err := requireTaxOK(domain.Invoice{TaxRetryCount: tc.tries, TaxFacts: domain.TaxFacts{TaxStatus: domain.InvoiceTaxPending, TaxErrorCode: tc.code}})
		if !errors.Is(err, errs.ErrInvalidState) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("code %q after %d tries: %v, want a wrong state saying %q", tc.code, tc.tries, err, tc.want)
		}
	}
	if err := requireTaxOK(domain.Invoice{TaxFacts: domain.TaxFacts{TaxStatus: "failed"}}); !errors.Is(err, errs.ErrInvalidState) {
		t.Errorf("tax status failed: %v, want it refused: only ok is accepted", err)
	}
	if err := requireTaxOK(domain.Invoice{TaxFacts: domain.TaxFacts{TaxStatus: domain.InvoiceTaxOK}}); err != nil {
		t.Errorf("tax status ok: %v, want it accepted", err)
	}
}
