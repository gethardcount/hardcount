package billing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tax"
)

var errBlip = errors.New("connection reset")

// A billing-profile read ERROR stops the tax calculation; it used to leave an
// empty profile, so tax was computed (and committed) without the customer's
// exemption, reverse charge, address and tax ID. A missing profile is "not
// set" and still computes.
func TestApplyTax_ProfileReadErrorFails(t *testing.T) {
	e := newManualEngine(1850, "VAT", map[string]domain.CustomerBillingProfile{})
	e.profiles = &taxProfiles{err: errBlip}
	lines := []domain.InvoiceLineItem{{AmountCents: 10000, Quantity: 1}}
	if _, err := e.taxLines(context.Background(), "t1", "cus_1", "USD", 10000, lines); !errors.Is(err, errBlip) {
		t.Fatalf("err = %v, want the profile read error", err)
	}

	e.profiles = &taxProfiles{profiles: map[string]domain.CustomerBillingProfile{}} // cus_1 has none
	if _, err := e.taxLines(context.Background(), "t1", "cus_1", "USD", 10000, []domain.InvoiceLineItem{{AmountCents: 10000, Quantity: 1}}); err != nil {
		t.Fatalf("no billing profile must still compute tax: %v", err)
	}
}

// guardCalcStore fails Record with recordErr and the expiry check's lookup
// with lookupErr; otherwise the lookup reads a calculation made at createdAt.
type guardCalcStore struct {
	lookupErr, recordErr error
	createdAt            time.Time
}

func (g *guardCalcStore) Record(context.Context, string, string, tax.Request, *tax.Result) (string, error) {
	return "taxcalc_x", g.recordErr
}
func (g *guardCalcStore) LookupCalculationUsableUntil(context.Context, string, string, string) (time.Time, error) {
	// A calculation recorded at createdAt whose response names no expiry.
	return g.createdAt.Add(tax.CalculationFallbackLifetime), g.lookupErr
}

// The commit's expiry check fails closed on a read error: it cannot tell
// whether the calculation has expired. A calculation with no row passes; an
// expired one keeps its stable code.
func TestTaxCalculationUsable_FailsClosedOnErrors(t *testing.T) {
	fresh := time.Now().UTC()
	newE := func(store *guardCalcStore) *Engine {
		return &Engine{taxCalcStore: store}
	}
	ctx := context.Background()

	if err := newE(&guardCalcStore{lookupErr: errBlip}).checkTaxCalculationUsable(ctx, "t1", "inv_1", "taxcalc_1"); !errors.Is(err, errBlip) {
		t.Errorf("lookup fails: err = %v, want the read error", err)
	}
	if err := newE(&guardCalcStore{lookupErr: errs.ErrNotFound}).checkTaxCalculationUsable(ctx, "t1", "inv_1", "taxcalc_1"); err != nil {
		t.Errorf("no audit row: err = %v, want nil", err)
	}
	if err := newE(&guardCalcStore{createdAt: fresh}).checkTaxCalculationUsable(ctx, "t1", "inv_1", "taxcalc_1"); err != nil {
		t.Errorf("fresh calc: err = %v, want nil", err)
	}
	err := newE(&guardCalcStore{createdAt: fresh.Add(-30 * time.Hour)}).checkTaxCalculationUsable(ctx, "t1", "inv_1", "taxcalc_1")
	if !errors.Is(err, errs.ErrInvalidState) || errs.Code(err) != "tax_calculation_expired" {
		t.Errorf("expired calc: err = %v, want an invalid-state error with code tax_calculation_expired", err)
	}

}

// failingSettings is taxSettings whose Get fails.
type failingSettings struct{ taxSettings }

func (*failingSettings) Get(context.Context, string) (domain.TenantSettings, error) {
	return domain.TenantSettings{}, errBlip
}

// A commit whose settings read or provider fails returns the error, so the
// retry job keeps the invoice.
func TestCommitTax_SettingsOrProviderErrorFails(t *testing.T) {
	noProvider := resolverFunc(func(context.Context, domain.TenantSettings) (tax.Provider, error) { return nil, errBlip })
	for name, e := range map[string]*Engine{
		"settings": {settings: &failingSettings{}, taxProviders: stubResolver(&stubProvider{})},
		"provider": {settings: &taxSettings{provider: "stripe_tax"}, taxProviders: noProvider},
	} {
		if err := wireBaseTax(e).CommitTax(context.Background(), "t1", "inv_1", "taxcalc_1"); !errors.Is(err, errBlip) {
			t.Errorf("%s: err = %v, want the read error", name, err)
		}
	}
}

// blipOncePricing fails the first read of one meter. Later reads work.
type blipOncePricing struct {
	*mockPricing
	meterID string
	blipped bool
}

func (b *blipOncePricing) GetMeter(ctx context.Context, tenantID, id string) (domain.Meter, error) {
	if id == b.meterID && !b.blipped {
		b.blipped = true
		return domain.Meter{}, errBlip
	}
	return b.mockPricing.GetMeter(ctx, tenantID, id)
}

// A meter that cannot be read fails the close, and no invoice is made without
// its usage.
func TestRunCycle_MeterReadBlipFailsTheClose(t *testing.T) {
	engine, _, _, pricing, invoices := setupEngine()
	engine.pricing = &blipOncePricing{mockPricing: pricing, meterID: "mtr_api"}
	count, errs := engine.RunCycle(postgres.WithLivemode(context.Background(), true), 50)
	if count != 0 || !errors.Is(errors.Join(errs...), errBlip) {
		t.Fatalf("RunCycle = %d invoice(s), %v; want no invoice and the read error", count, errs)
	}
	if len(invoices.invoices) != 0 {
		t.Fatalf("%d invoice(s) stored; a meter read blip must not bill", len(invoices.invoices))
	}
}

// A billing-profile read ERROR stops the close instead of labelling the
// invoice with the next source's currency; no profile at all still bills in
// the plan's currency.
func TestRunCycle_CurrencyProfileReadErrorFails(t *testing.T) {
	engine, _, _, _, invoices := setupEngine()
	// Only the first profile read fails — the currency lookup, which runs
	// before tax — so a later read (tax) succeeds and only the currency
	// fix can stop the invoice.
	engine.profiles = &blipFirstProfile{taxProfiles: &taxProfiles{profiles: map[string]domain.CustomerBillingProfile{}}}
	if count, errs := engine.RunCycle(postgres.WithLivemode(context.Background(), true), 50); count != 0 || len(errs) == 0 || len(invoices.invoices) != 0 {
		t.Fatalf("RunCycle = %d invoice(s), stored=%d, errs %v; want none and an error", count, len(invoices.invoices), errs)
	}

	engine, _, _, _, invoices = setupEngine()
	engine.profiles = &taxProfiles{profiles: map[string]domain.CustomerBillingProfile{}}
	if count, errs := engine.RunCycle(postgres.WithLivemode(context.Background(), true), 50); count != 1 || len(errs) != 0 {
		t.Fatalf("no profile: RunCycle = %d, %v; want 1 invoice", count, errs)
	}
	if got := invoices.invoices[0].Currency; got != "USD" {
		t.Errorf("currency = %q, want the plan's USD", got)
	}
}

type blipFirstProfile struct {
	*taxProfiles
	n int
}

func (b *blipFirstProfile) GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error) {
	b.n++
	if b.n == 1 {
		return domain.CustomerBillingProfile{}, errBlip
	}
	return b.taxProfiles.GetBillingProfile(ctx, tenantID, customerID)
}
