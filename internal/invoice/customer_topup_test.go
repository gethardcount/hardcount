package invoice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

type settingsWith domain.TenantSettings

func (s settingsWith) Get(context.Context, string) (domain.TenantSettings, error) {
	return domain.TenantSettings(s), nil
}

type stripeIs bool

func (c stripeIs) KeyStateFor(context.Context, string, bool) (domain.StripeKeyState, error) {
	return c.state(), nil
}

func (c stripeIs) state() domain.StripeKeyState {
	if c {
		return domain.StripeKeyConnected
	}
	return domain.StripeKeyNone
}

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
	svc := testparts.Fill(NewService(newMemStore(), nil, newMemNumberer().withSettings(settingsWith(ts))))
	svc.SetStripeReadiness(stripe)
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
		{"Stripe not connected", on, false, true, 2000, errs.CodeOnlinePaymentUnavailable, "", "connected Stripe for test payments"},
		{"no payment page address", on, true, false, 2000, errs.CodeOnlinePaymentUnavailable, "", "HOSTED_INVOICE_BASE_URL"},
		{"under the smallest", on, true, true, 499, "", "amount_cents", "The smallest purchase is 5.00."},
		{"over the grant cap", on, true, true, domain.MaxCreditGrantCents + 1, "", "amount_cents", "The largest purchase is 1,000,000.00."},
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

// With a key Stripe refused, credit can't be bought online either. The
// customer is told before any tax call, with the same code as with no key.
func TestStartCustomerTopup_RefusedKey(t *testing.T) {
	ctx := postgres.WithLivemode(context.Background(), false)
	smallest := int64(500)
	taxer := &countingTaxer{}
	svc := newPurchaseService(domain.TenantSettings{DefaultCurrency: "USD", CustomerTopupMinCents: &smallest}, true, true, taxer)
	svc.SetStripeReadiness(&countingStripe{state: domain.StripeKeyRefused})
	_, err := svc.StartCustomerTopup(ctx, "t1", "cus_1", 2000)
	if errs.Code(err) != errs.CodeOnlinePaymentUnavailable || !strings.Contains(err.Error(), "isn't taking test payments") {
		t.Errorf("err = %v (code %q), want %s saying the seller isn't taking test payments", err, errs.Code(err), errs.CodeOnlinePaymentUnavailable)
	}
	if taxer.calls != 0 {
		t.Errorf("tax provider asked %d times, want 0", taxer.calls)
	}
}

// A refusal reaches the customer in words for them, with its status and code:
// the operator's words name steps only the seller can take. Each says who
// can fix it: the customer, by waiting, or the seller.
func TestStartCustomerTopup_RefusalInTheCustomersWords(t *testing.T) {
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
		{"a location not taxed", errs.Invalid("customer", "The tax provider can't tax this customer's location: x. Add a tax registration for it in Stripe.").WithCode("tax_jurisdiction_unsupported"),
			errs.ErrValidation, "We can't work out the tax for your location. Contact Acme."},
		{"an outage", errs.Unavailable("tax_provider_outage", "The tax provider could not work out the tax: stripe 500. Try again.", errors.New("stripe 500")),
			errs.ErrUnavailable, "We can't work out the tax on this purchase right now. Try again in a few minutes."},
		{"the seller's tax keys", errs.Unavailable("tax_provider_auth", "The tax provider could not work out the tax: bad key. Try again.", errors.New("401")),
			errs.ErrUnavailable, "We can't work out the tax on this purchase. Contact Acme."},
		{"currency unread", fmt.Errorf("%w: db down", ErrCurrencyUnavailable),
			errs.ErrUnavailable, "We can't start this purchase right now. Try again in a few minutes."},
		{"another refusal", errs.InvalidState("this customer is billed in EUR (billing profile); a manual invoice uses the customer's currency").WithCode("customer_currency_conflict"),
			errs.ErrInvalidState, "We can't start this purchase. Contact Acme."},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := newPurchaseService(ts, true, true, &countingTaxer{err: c.taxErr}).StartCustomerTopup(ctx, "t1", "cus_1", 2000)
			wantCode := errs.Code(c.taxErr)
			if wantCode == "" {
				wantCode = "currency_unavailable"
			}
			de, ok := errors.AsType[*errs.DomainError](err)
			if !ok || !errors.Is(err, c.wantKind) || de.Code != wantCode || de.Message != c.wantWords {
				t.Errorf("err = %#v, want kind %v, code %q, message %q", err, c.wantKind, wantCode, c.wantWords)
			}
		})
	}
}

// The cost link offers what StartCustomerTopup sells: nothing when it would
// refuse every amount, else the smallest amount in the top-up's currency. A
// failed read is an error, not "nothing to buy".
func TestCustomerTopupOfferFor(t *testing.T) {
	ctx := postgres.WithLivemode(context.Background(), false)
	smallest := int64(500)
	on := domain.TenantSettings{DefaultCurrency: "USD", CustomerTopupMinCents: &smallest}
	for _, c := range []struct {
		name        string
		settings    domain.TenantSettings
		stripe      stripeIs
		pageAddress bool
		facts       currencyFactsFake
		want        *CustomerTopupOffer
	}{
		{"purchases off", domain.TenantSettings{DefaultCurrency: "USD"}, true, true, currencyFactsFake{}, nil},
		{"Stripe not connected", on, false, true, currencyFactsFake{}, nil},
		{"no payment page address", on, true, false, currencyFactsFake{}, nil},
		{"a currency Create refuses", on, true, true, currencyFactsFake{profile: "EUR", plan: "USD"}, nil},
		{"the account's currency", on, true, true, currencyFactsFake{}, &CustomerTopupOffer{Currency: "USD", MinCents: 500}},
		{"the customer's billing currency", on, true, true, currencyFactsFake{profile: "EUR"}, &CustomerTopupOffer{Currency: "EUR", MinCents: 500}},
	} {
		t.Run(c.name, func(t *testing.T) {
			svc := newPurchaseService(c.settings, c.stripe, c.pageAddress, &countingTaxer{})
			svc.SetCustomerCurrencyFacts(c.facts)
			got, err := svc.CustomerTopupOfferFor(ctx, "t1", "cus_1")
			if err != nil || (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
				t.Errorf("offer %+v, err %v; want %+v", got, err, c.want)
			}
		})
	}

	t.Run("a failed read of the currency", func(t *testing.T) {
		svc := newPurchaseService(on, true, true, &countingTaxer{})
		svc.SetCustomerCurrencyFacts(currencyFactsFake{err: errors.New("db down")})
		if got, err := svc.CustomerTopupOfferFor(ctx, "t1", "cus_1"); !errors.Is(err, ErrCurrencyUnavailable) {
			t.Errorf("offer %+v, err %v; want ErrCurrencyUnavailable", got, err)
		}
	})

	t.Run("a failed read of the Stripe connection", func(t *testing.T) {
		svc := newPurchaseService(on, true, true, &countingTaxer{})
		svc.SetStripeReadiness(stripeUnread{})
		if got, err := svc.CustomerTopupOfferFor(ctx, "t1", "cus_1"); err == nil {
			t.Errorf("offer %+v with no error; want the read's error", got)
		}
	})
}

// stripeUnread is a Stripe checker whose read fails.
type stripeUnread struct{}

func (stripeUnread) KeyStateFor(context.Context, string, bool) (domain.StripeKeyState, error) {
	return "", errors.New("decrypt the Stripe key")
}
