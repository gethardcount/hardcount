package invoice

import (
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
)

// The refusal of a finalize whose tax is pending says who acts next.
func TestErrTaxPending_SaysWhoActsNext(t *testing.T) {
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
		err := errTaxPending(domain.Invoice{TaxRetryCount: tc.tries, TaxFacts: domain.TaxFacts{TaxErrorCode: tc.code}})
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("code %q after %d tries: %v, want it to say %q", tc.code, tc.tries, err, tc.want)
		}
	}
}
