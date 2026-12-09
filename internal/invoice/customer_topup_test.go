package invoice

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

type settingsWith domain.TenantSettings

func (s settingsWith) Get(context.Context, string) (domain.TenantSettings, error) {
	return domain.TenantSettings(s), nil
}

type stripeIs bool

func (c stripeIs) HasFor(context.Context, string, bool) (bool, error) { return bool(c), nil }

// countingTaxer answers err, or the line with no tax, and counts its calls.
type countingTaxer struct {
	calls int
	err   error
}

func (c *countingTaxer) TaxTopup(_ context.Context, _, _, _ string, line domain.InvoiceLineItem) (domain.TopupTax, error) {
	c.calls++
	if c.err != nil {
		return domain.TopupTax{}, c.err
	}
	return domain.TopupTax{Line: line, SubtotalCents: line.AmountCents}, nil
}

func newPurchaseService(ts domain.TenantSettings, stripe stripeIs, pageAddress bool, taxer *countingTaxer) *Service {
	svc := NewService(newMemStore(), nil, newMemNumberer().withSettings(settingsWith(ts)))
	svc.SetStripeChecker(stripe)
	svc.SetHostedPayConfigured(pageAddress)
	svc.SetTopupTaxer(taxer)
	return svc
}

// Each refusal of a customer's purchase comes before the tax provider is
// asked, and says which it is.
func TestStartCustomerTopup_RefusesBeforeTheTaxCall(t *testing.T) {
	ctx := postgres.WithLivemode(context.Background(), false)
	smallest := int64(500)
	on := domain.TenantSettings{DefaultCurrency: "USD", CustomerTopupMinCents: &smallest}
	for _, c := range []struct {
		name        string
		settings    domain.TenantSettings
		stripe      stripeIs
		pageAddress bool
		amount      int64
		wantCode    string
		wantField   string
		wantWords   string
	}{
		{"purchases off", domain.TenantSettings{DefaultCurrency: "USD"}, true, true, 2000, CustomerTopupOffCode, "", "doesn't sell credit"},
		{"Stripe not connected", on, false, true, 2000, errs.CodeOnlinePaymentUnavailable, "", "connected Stripe"},
		{"no payment page address", on, true, false, 2000, errs.CodeOnlinePaymentUnavailable, "", "HOSTED_INVOICE_BASE_URL"},
		{"under the smallest", on, true, true, 499, "", "amount_cents", "at least 500"},
		{"over the grant cap", on, true, true, maxCommitGrantCents + 1, "", "amount_cents", "cannot exceed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			taxer := &countingTaxer{}
			_, err := newPurchaseService(c.settings, c.stripe, c.pageAddress, taxer).StartCustomerTopup(ctx, "t1", "cus_1", c.amount)
			if err == nil || errs.Code(err) != c.wantCode || errs.Field(err) != c.wantField || !strings.Contains(err.Error(), c.wantWords) {
				t.Errorf("err = %v (code %q, field %q); want code %q, field %q, words %q", err, errs.Code(err), errs.Field(err), c.wantCode, c.wantField, c.wantWords)
			}
			if taxer.calls != 0 {
				t.Errorf("tax provider asked %d times, want 0", taxer.calls)
			}
		})
	}
}

// A tax refusal reaches the customer in words for them, with its code: the
// operator's words name steps only the seller can take.
func TestStartCustomerTopup_TaxRefusalInTheCustomersWords(t *testing.T) {
	ctx := postgres.WithLivemode(context.Background(), false)
	smallest := int64(500)
	ts := domain.TenantSettings{DefaultCurrency: "USD", CustomerTopupMinCents: &smallest, CompanyName: "Acme"}
	for _, c := range []struct {
		name      string
		taxErr    error
		wantKind  error
		wantWords string
	}{
		{"no address", errs.Invalid("customer", "The tax provider can't tax this customer: no country. Fix the customer's billing details, then try again.").WithCode("tax_customer_data_invalid"),
			errs.ErrValidation, "We can't work out the tax on this purchase. Contact Acme to update your billing details."},
		{"an outage", errs.Unavailable("tax_provider_outage", "The tax provider could not work out the tax: stripe 500. Try again.", errors.New("stripe 500")),
			errs.ErrUnavailable, "We can't work out the tax on this purchase right now. Try again in a few minutes."},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := newPurchaseService(ts, true, true, &countingTaxer{err: c.taxErr}).StartCustomerTopup(ctx, "t1", "cus_1", 2000)
			de, ok := errors.AsType[*errs.DomainError](err)
			if !ok || !errors.Is(err, c.wantKind) || de.Code != errs.Code(c.taxErr) || de.Message != c.wantWords {
				t.Errorf("err = %#v, want kind %v, code %q, message %q", err, c.wantKind, errs.Code(c.taxErr), c.wantWords)
			}
		})
	}
}
