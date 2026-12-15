package invoice

import (
	"errors"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// The refusal of an invoice whose tax is not ok is a wrong state with code
// "tax_" plus its tax error code, and its message says what to do before
// finalizing again.
func TestRequireTaxOK_NamesTheCause(t *testing.T) {
	for _, tc := range []struct {
		code     string
		wantCode string
		want     string
	}{
		{"provider_outage", "tax_provider_outage", "finalize again once it is back"},
		{"", "tax_unknown", "finalize again later"},
		{"customer_data_invalid", "tax_customer_data_invalid", "fix it, then finalize again"},
		{"provider_not_configured", "tax_provider_not_configured", "connect Stripe, or choose another tax provider in Settings, which changes both live and test; then finalize again"},
	} {
		err := requireTaxOK(domain.Invoice{TaxFacts: domain.TaxFacts{TaxStatus: domain.InvoiceTaxPending, TaxErrorCode: tc.code}})
		if !errors.Is(err, errs.ErrInvalidState) || errs.Code(err) != tc.wantCode || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("tax error %q: got %v with code %q, want ErrInvalidState with code %q saying %q",
				tc.code, err, errs.Code(err), tc.wantCode, tc.want)
		}
	}
	if err := requireTaxOK(domain.Invoice{TaxFacts: domain.TaxFacts{TaxStatus: "failed"}}); !errors.Is(err, errs.ErrInvalidState) {
		t.Errorf("tax status failed: %v, want it refused: only ok is accepted", err)
	}
	if err := requireTaxOK(domain.Invoice{TaxFacts: domain.TaxFacts{TaxStatus: domain.InvoiceTaxOK}}); err != nil {
		t.Errorf("tax status ok: %v, want it accepted", err)
	}
}
