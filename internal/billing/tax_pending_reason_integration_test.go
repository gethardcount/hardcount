package billing_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/tax"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// fixedTaxResolver resolves every tenant to one provider.
type fixedTaxResolver struct{ p tax.Provider }

func (r fixedTaxResolver) Resolve(context.Context, domain.TenantSettings) (tax.Provider, error) {
	return r.p, nil
}

// failingTax fails every calculation with err.
type failingTax struct {
	tax.Provider
	err error
}

func (p failingTax) Calculate(context.Context, tax.Request) (*tax.Result, error) {
	return nil, p.err
}

// TestTaxDeferredFinalize_ReasonCutInsideACharacter_SavesTheDraft: Stripe
// Tax fails when an invoice you made is finalized, and its error is long and
// not plain ASCII. The invoice stays a draft with tax pending, and the error,
// cut before the character the cut would split, goes in tax_pending_reason.
// Postgres refuses text that is not valid UTF-8 (SQLSTATE 22021), so a cut
// that split the character failed the write.
//
// Two cuts feed the column: tax.CleanMessage keeps 200 bytes of a plain
// error and adds "…", and the engine keeps 500 bytes of the message in a
// Stripe JSON envelope.
func TestTaxDeferredFinalize_ReasonCutInsideACharacter_SavesTheDraft(t *testing.T) {
	db := testutil.SetupTestDB(t)
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{
			name: "plain error, 200-byte cut",
			err:  errors.New(strings.Repeat("a", 199) + "é and more" + strings.Repeat("b", 100)),
			want: strings.Repeat("a", 199) + "…",
		},
		{
			name: "JSON envelope, 500-byte cut",
			err:  errors.New(`stripe tax: {"message":"` + strings.Repeat("a", 499) + `é and more"}`),
			want: strings.Repeat("a", 499),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newComposedRig(t, db, "Tax Reason "+tc.name, 20)
			r.engine.SetTaxProviderResolver(fixedTaxResolver{failingTax{Provider: tax.NewNoneProvider(), err: tc.err}})
			draft := r.create(t, []int64{1000})
			_, _ = r.svc.Finalize(r.ctx, r.tenantID, draft.ID) // the provider fails: the invoice waits

			inv, err := r.invoices.Get(r.ctx, r.tenantID, draft.ID)
			if err != nil {
				t.Fatalf("get invoice: %v", err)
			}
			if inv.Status != domain.InvoiceDraft || inv.TaxStatus != domain.InvoiceTaxPending {
				t.Errorf("invoice status/tax = %s/%s, want draft/pending", inv.Status, inv.TaxStatus)
			}
			if inv.TaxPendingReason != tc.want {
				t.Errorf("tax_pending_reason = %q, want %q", inv.TaxPendingReason, tc.want)
			}
		})
	}
}
