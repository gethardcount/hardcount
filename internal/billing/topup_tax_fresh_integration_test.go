package billing_test

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/tax"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
	"github.com/gethardcount/hardcount/internal/webhook"
)

// A top-up's tax is worked out again before a payment when it is not
// current (invoice.Service.RefreshTopupTax). These tests drive the real
// engine, invoice service and store against real Postgres.

// freshTax is a Stripe Tax stand-in: the manual provider's arithmetic, a
// calculation id per call, calculations usable for 90 days, and each line
// stamped with the tax code it was taxed under, as Stripe's.
type freshTax struct {
	tax.Provider
	calls int
}

func (p *freshTax) Name() string { return "stripe_tax" }

func (p *freshTax) Calculate(ctx context.Context, req tax.Request) (*tax.Result, error) {
	p.calls++
	res, err := p.Provider.Calculate(ctx, req)
	if err != nil {
		return nil, err
	}
	res.Provider = "stripe_tax"
	res.CalculationID = fmt.Sprintf("taxcalc_fresh_%d", p.calls)
	for i := range res.Lines {
		res.Lines[i].TaxCode = cmp.Or(req.LineItems[i].TaxCode, req.DefaultTaxCode)
	}
	res.ResponseRaw = fmt.Appendf(nil, `{"expires_at": %d}`, time.Now().Add(90*24*time.Hour).Unix())
	return res, nil
}

type freshRig struct {
	t         *testing.T
	ctx       context.Context
	db        *postgres.DB
	tenantID  string
	custID    string
	store     *invoice.PostgresStore
	svc       *invoice.Service
	engine    *billing.Engine
	settings  *tenant.SettingsStore
	customers *customer.PostgresStore
	tax       *freshTax
}

// newFreshRig sets up an account on Stripe Tax at 10%, as the router wires
// it: the engine taxes a top-up, and its payment numbers it and grants the
// credit. Its settings were saved an hour ago. A save within
// invoice.topupTaxSaveLead (5 minutes) of a calculation counts as after it,
// so the tests that need a calculation current after a save set the times
// apart.
func newFreshRig(t *testing.T, name string) *freshRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, name)
	customers := customer.NewPostgresStore(db)
	cust, err := customers.Create(ctx, tenantID, domain.Customer{ExternalID: "cus_fresh", DisplayName: "Fresh Buyer"})
	if err != nil {
		t.Fatalf("customer: %v", err)
	}
	settings := tenant.NewSettingsStore(db)
	if _, err := settings.Update(ctx, tenantID, func(ts *domain.TenantSettings) error {
		ts.TaxProvider = "stripe_tax"
		return nil
	}); err != nil {
		t.Fatalf("settings: %v", err)
	}
	outbox := webhook.NewOutboxStore(db)
	store := invoice.NewPostgresStore(db)
	store.SetOutboxEnqueuer(outbox)
	creditStore := credit.NewPostgresStore(db)
	creditStore.SetOutboxEnqueuer(outbox)
	creditSvc := credit.NewService(creditStore)
	store.SetCommitFunder(creditSvc)
	store.SetInvoiceNumberer(settings)
	ft := &freshTax{Provider: tax.NewManualProvider(10, "VAT")}
	engine := billing.NewEngine(
		&subStoreAdapter{subscription.NewPostgresStore(db)}, &usageStoreAdapter{usage.NewPostgresStore(db)},
		&pricingStoreAdapter{store: pricing.NewPostgresStore(db)}, &invoiceStoreAdapter{store},
		creditSvc, settings, testPaymentSetupsNoPM{}, testChargerSentinel{}, clock.Real(), customers,
	)
	engine.SetTaxProviderResolver(fixedTaxResolver{ft})
	engine.SetTaxCalculationStore(tax.NewPostgresStore(db))
	svc := invoice.NewService(store, clock.Real(), settings)
	svc.SetTopupTaxer(engine)
	r := &freshRig{t: t, ctx: ctx, db: db, tenantID: tenantID, custID: cust.ID, store: store, svc: svc,
		engine: engine, settings: settings, customers: customers, tax: ft}
	r.exec(`UPDATE tenant_settings SET updated_at = now() - interval '1 hour' WHERE tenant_id = $1`, tenantID)
	return r
}

// aged moves the top-up's calculations 20 minutes back, so a save made now
// and set 10 minutes back reads as after them and before the next one.
func (r *freshRig) aged(inv domain.Invoice) {
	r.t.Helper()
	r.exec(`UPDATE tax_calculations SET created_at = created_at - interval '20 minutes' WHERE invoice_id = $1`, inv.ID)
}

// topup creates a top-up selling $100 of credit for $90, plus $9 of tax.
func (r *freshRig) topup() domain.Invoice {
	r.t.Helper()
	grant := int64(10000)
	inv, err := r.svc.Create(r.ctx, r.tenantID, invoice.CreateInput{CustomerID: r.custID, Currency: "USD",
		LineItems: []invoice.AddLineItemInput{{Description: "Prepaid credit", Quantity: 1, UnitAmountCents: 9000, CommitGrantedCents: &grant}}})
	if err != nil {
		r.t.Fatalf("create top-up: %v", err)
	}
	if inv.TotalAmountCents != 9900 || inv.TaxCalculationID != "taxcalc_fresh_1" {
		r.t.Fatalf("top-up total/calculation = %d/%s, want 9900/taxcalc_fresh_1", inv.TotalAmountCents, inv.TaxCalculationID)
	}
	return inv
}

func (r *freshRig) exec(query string, args ...any) {
	r.t.Helper()
	tx, err := r.db.BeginTx(r.ctx, postgres.TxBypass, "")
	if err != nil {
		r.t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(r.ctx, query, args...); err != nil {
		r.t.Fatalf("%s: %v", query, err)
	}
	if err := tx.Commit(); err != nil {
		r.t.Fatal(err)
	}
}

func (r *freshRig) get(id string) domain.Invoice {
	r.t.Helper()
	inv, err := r.store.Get(r.ctx, r.tenantID, id)
	if err != nil {
		r.t.Fatal(err)
	}
	return inv
}

func (r *freshRig) saveProfile() {
	r.t.Helper()
	if _, err := r.customers.UpsertBillingProfile(r.ctx, r.tenantID, domain.CustomerBillingProfile{
		CustomerID: r.custID, Country: "DE", ProfileStatus: domain.BillingProfileIncomplete,
	}); err != nil {
		r.t.Fatalf("save profile: %v", err)
	}
}

// A payment recorded for a top-up whose calculation has ended, or that has
// none (one an earlier release created), works the tax out again first. Before,
// the payment issued the top-up and granted its credit, and its tax was never
// reported: the commit sweep skips a calculation that has ended. Now the paid
// top-up names a new calculation the sweep commits.
func TestTopupTax_RecordAfterItsCalculationEnded_TaxesItAgain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ended string
	}{
		{name: "calculation ended", ended: `UPDATE tax_calculations SET response = jsonb_build_object('expires_at', extract(epoch FROM now() - interval '1 hour')::bigint) WHERE invoice_id = $1`},
		{name: "no calculation", ended: `UPDATE tax_calculations SET invoice_id = NULL WHERE invoice_id = $1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newFreshRig(t, "Topup Tax Record "+tc.name)
			inv := r.topup()
			r.exec(tc.ended, inv.ID)

			paid, err := r.svc.RecordOfflinePayment(r.ctx, r.tenantID, inv.ID, "Wire")
			if err != nil {
				t.Fatalf("record payment: %v", err)
			}
			if paid.Status != domain.InvoicePaid || paid.AmountPaidCents != 9900 || paid.TaxCalculationID != "taxcalc_fresh_2" {
				t.Fatalf("status/paid/calculation = %s/%d/%s, want paid/9900/taxcalc_fresh_2", paid.Status, paid.AmountPaidCents, paid.TaxCalculationID)
			}
			pending, err := r.store.ListPendingTaxCommit(r.ctx, 500, false)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(pending, func(p domain.Invoice) bool { return p.ID == inv.ID }) {
				t.Error("the paid top-up is not in the tax commit list: its tax would never be reported")
			}
		})
	}
}

// A charge after the customer's billing profile was saved works the tax out
// again; the new calculation is linked, so the next charge finds it current.
func TestTopupTax_ChargeAfterAProfileSave_TaxesItAgain(t *testing.T) {
	r := newFreshRig(t, "Topup Tax Profile")
	inv := r.topup()
	r.aged(inv)
	r.saveProfile()
	r.exec(`UPDATE customer_billing_profiles SET updated_at = now() - interval '10 minutes' WHERE customer_id = $1`, r.custID)

	if err := r.svc.RefreshTopupTax(r.ctx, inv); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if got := r.get(inv.ID); got.TaxCalculationID != "taxcalc_fresh_2" || got.TotalAmountCents != 9900 || got.TaxRetryCount != 0 {
		t.Fatalf("calculation/total/retries = %s/%d/%d, want taxcalc_fresh_2/9900/0", got.TaxCalculationID, got.TotalAmountCents, got.TaxRetryCount)
	}
	if err := r.svc.RefreshTopupTax(r.ctx, r.get(inv.ID)); err != nil || r.tax.calls != 2 {
		t.Errorf("second refresh: %v, %d calculations, want none new (2)", err, r.tax.calls)
	}
}

// The operator raises the rate and changes the product tax code after the
// top-up was sold. The charge is refused with 409 and both totals; the
// top-up keeps the new total, taxed under the new code, which the next
// charge takes without a third calculation.
func TestTopupTax_ChangedTotalIsRefusedWithTheNewTotal(t *testing.T) {
	r := newFreshRig(t, "Topup Tax Changed")
	inv := r.topup()
	r.aged(inv)
	r.tax.Provider = tax.NewManualProvider(20, "VAT")
	if _, err := r.settings.Update(r.ctx, r.tenantID, func(ts *domain.TenantSettings) error {
		ts.TaxName = "VAT 20%"
		ts.DefaultProductTaxCode = "txcd_10103000"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE tenant_settings SET updated_at = now() - interval '10 minutes' WHERE tenant_id = $1`, r.tenantID)

	err := r.svc.RefreshTopupTax(r.ctx, inv)
	if errs.Code(err) != invoice.TopupTotalChangedCode || !strings.Contains(err.Error(), "from 99.00 USD to 108.00 USD") {
		t.Fatalf("refresh = %v, want topup_total_changed naming both totals", err)
	}
	got := r.get(inv.ID)
	if !got.UnpaidTopup() || got.TotalAmountCents != 10800 || got.AmountDueCents != 10800 {
		t.Fatalf("status/total/due = %s/%d/%d, want an unpaid top-up at 10800", got.Status, got.TotalAmountCents, got.AmountDueCents)
	}
	if err := r.svc.RefreshTopupTax(r.ctx, got); err != nil || r.tax.calls != 2 {
		t.Errorf("next refresh: %v, %d calculations, want none new (2)", err, r.tax.calls)
	}
	lines, err := r.store.ListLineItems(r.ctx, r.tenantID, inv.ID)
	if err != nil || len(lines) != 1 || lines[0].TaxCode != "txcd_10103000" {
		t.Errorf("line tax code: %v, %+v, want txcd_10103000", err, lines)
	}
}

// While a payment may be in flight, the tax is not worked out again: the
// write is refused and the top-up keeps the total that payment may be
// taking. A charge goes on to its claim, which decides; a recorded payment
// whose calculation has ended is refused.
func TestTopupTax_NoRecalculationWhileAPaymentIsInFlight(t *testing.T) {
	for _, tc := range []struct {
		name, inFlight string
	}{
		{name: "charge hold", inFlight: `UPDATE invoices SET auto_charge_claimed_until = now() + interval '5 minutes' WHERE id = $1`},
		{name: "payment processing", inFlight: `UPDATE invoices SET payment_status = 'processing' WHERE id = $1`},
		{name: "hosted page open", inFlight: `INSERT INTO checkout_sessions (id, tenant_id, invoice_id, livemode, amount_cents, currency)
			SELECT 'hc_cs_fresh', tenant_id, id, livemode, amount_due_cents, currency FROM invoices WHERE id = $1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newFreshRig(t, "Topup Tax In Flight "+tc.name)
			inv := r.topup()
			r.exec(tc.inFlight, inv.ID)
			r.saveProfile()

			if _, err := r.engine.RetaxTopup(r.ctx, r.tenantID, inv.ID); errs.Code(err) != "payment_in_flight" {
				t.Fatalf("retax = %v, want payment_in_flight", err)
			}
			if err := r.svc.RefreshTopupTax(r.ctx, inv); err != nil {
				t.Errorf("refresh for a charge = %v, want nil: the claim decides", err)
			}
			if got := r.get(inv.ID); got.TaxCalculationID != "taxcalc_fresh_1" || got.TotalAmountCents != 9900 {
				t.Errorf("calculation/total = %s/%d, want taxcalc_fresh_1/9900 kept", got.TaxCalculationID, got.TotalAmountCents)
			}
		})
	}
	t.Run("recorded payment", func(t *testing.T) {
		r := newFreshRig(t, "Topup Tax In Flight Record")
		inv := r.topup()
		r.exec(`INSERT INTO checkout_sessions (id, tenant_id, invoice_id, livemode, amount_cents, currency)
			SELECT 'hc_cs_fresh', tenant_id, id, livemode, amount_due_cents, currency FROM invoices WHERE id = $1`, inv.ID)
		r.exec(`UPDATE tax_calculations SET invoice_id = NULL WHERE invoice_id = $1`, inv.ID)
		if _, err := r.svc.RecordOfflinePayment(r.ctx, r.tenantID, inv.ID, "Wire"); errs.Code(err) != "payment_in_flight" {
			t.Fatalf("record = %v, want payment_in_flight", err)
		}
		if got := r.get(inv.ID); !got.UnpaidTopup() {
			t.Errorf("status = %s, want an unpaid top-up", got.Status)
		}
	})
}
