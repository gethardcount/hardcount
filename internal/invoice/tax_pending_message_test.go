package invoice

import (
	"errors"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// The refusal of an invoice whose tax is not ok is a wrong state with code
// "tax_" plus its tax error code, and it says who acts next.
func TestRequireTaxOK_SaysWhoActsNext(t *testing.T) {
	for _, tc := range []struct {
		code     string
		tries    int
		wantCode string
		want     string
	}{
		{"provider_outage", 0, "tax_provider_outage", "automatic retry in progress"},
		{"provider_outage", domain.MaxTaxRetryAttempts, "tax_provider_outage", "retry tax manually"},
		{"", 0, "tax_unknown", "automatic retry in progress"},
		{"customer_data_invalid", 0, "tax_customer_data_invalid", "operator action required (customer_data_invalid)"},
	} {
		err := requireTaxOK(domain.Invoice{TaxRetryCount: tc.tries, TaxFacts: domain.TaxFacts{TaxStatus: domain.InvoiceTaxPending, TaxErrorCode: tc.code}})
		if !errors.Is(err, errs.ErrInvalidState) || errs.Code(err) != tc.wantCode || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("tax error %q after %d tries: got %v with code %q, want ErrInvalidState with code %q saying %q",
				tc.code, tc.tries, err, errs.Code(err), tc.wantCode, tc.want)
		}
	}
	if err := requireTaxOK(domain.Invoice{TaxFacts: domain.TaxFacts{TaxStatus: "failed"}}); !errors.Is(err, errs.ErrInvalidState) {
		t.Errorf("tax status failed: %v, want it refused: only ok is accepted", err)
	}
	if err := requireTaxOK(domain.Invoice{TaxFacts: domain.TaxFacts{TaxStatus: domain.InvoiceTaxOK}}); err != nil {
		t.Errorf("tax status ok: %v, want it accepted", err)
	}
}
