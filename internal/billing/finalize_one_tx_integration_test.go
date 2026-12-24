package billing_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/billing"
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
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
	"github.com/gethardcount/hardcount/internal/usage"
)

// hookedTax is a Stripe Tax stand-in: 10% on top, a calculation id per call.
// fail makes a calculation fail, and onCalculate runs once, after the next
// calculation is worked out and before its answer returns.
type hookedTax struct {
	tax.Provider
	calls       int
	fail        error
	onCalculate func()
}

func (p *hookedTax) Name() string { return "stripe_tax" }

func (p *hookedTax) Calculate(ctx context.Context, req tax.Request) (*tax.Result, error) {
	if p.fail != nil {
		return nil, p.fail
	}
	p.calls++
	res, err := p.Provider.Calculate(ctx, req)
	if err != nil {
		return nil, err
	}
	res.CalculationID = fmt.Sprintf("taxcalc_%d", p.calls)
	if f := p.onCalculate; f != nil {
		p.onCalculate = nil
		f()
	}
	return res, nil
}

// fixedTaxResolver resolves every tenant to one provider.
type fixedTaxResolver struct{ p tax.Provider }

func (r fixedTaxResolver) Resolve(context.Context, domain.TenantSettings) (tax.Provider, error) {
	return r.p, nil
}

// failingAudit writes the finalize audit row, then fails while fail is set.
type failingAudit struct {
	*audit.Logger
	fail  bool
	total any // the total the last finalize row recorded
}

func (a *failingAudit) LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error {
	a.total = e.Metadata["total_amount_cents"]
	if err := a.Logger.LogInTx(ctx, tx, e); err != nil {
		return err
	}
	if a.fail {
		return errors.New("connection reset")
	}
	return nil
}

// finalizeRig is one customer in Berlin, and the invoice service and engine a
// finalize runs on.
type finalizeRig struct {
	t         *testing.T
	ctx       context.Context
	db        *postgres.DB
	tenantID  string
	customers *customer.PostgresStore
	custID    string
	store     *invoice.PostgresStore
	svc       *invoice.Service
	tax       *hookedTax
	audit     *failingAudit
	committed []string // the calculations sent to Stripe to commit
}

// CommitTax records the calculation a finalize commits (invoice.TaxCommitter).
func (r *finalizeRig) CommitTax(_ context.Context, _, _, calculationID string) error {
	r.committed = append(r.committed, calculationID)
	return nil
}

func newFinalizeRig(t *testing.T, name string) *finalizeRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, name)
	customers := customer.NewPostgresStore(db)
	cust, err := customers.Create(ctx, tenantID, domain.Customer{ExternalID: "cus_fin", DisplayName: "Finalize Buyer"})
	if err != nil {
		t.Fatalf("customer: %v", err)
	}
	settings := tenant.NewSettingsStore(db)
	store := invoice.NewPostgresStore(db)
	engine := billing.NewEngine(
		&subStoreAdapter{subscription.NewPostgresStore(db)}, &usageStoreAdapter{usage.NewPostgresStore(db)},
		&pricingStoreAdapter{store: pricing.NewPostgresStore(db)}, &invoiceStoreAdapter{store},
		nil, settings, testPaymentSetupsNoPM{}, testChargerSentinel{}, clock.Real(), customers,
	)
	r := &finalizeRig{t: t, ctx: ctx, db: db, tenantID: tenantID, customers: customers, custID: cust.ID, store: store,
		svc: testparts.Fill(invoice.NewService(store, clock.Real(), settings)),
		tax: &hookedTax{Provider: tax.NewManualProvider(10, "VAT")}, audit: &failingAudit{Logger: audit.NewLogger(db)}}
	engine.SetTaxProviderResolver(fixedTaxResolver{r.tax})
	engine.SetTaxCalculationStore(tax.NewPostgresStore(db))
	r.svc.SetInvoiceTaxer(engine)
	r.svc.SetTaxCommitter(r)
	r.svc.SetAuditLogger(r.audit)
	r.moveBuyer("Alte Strasse 1", "Berlin", "10115", "DE111111111")
	return r
}

// moveBuyer changes the customer's address and tax ID.
func (r *finalizeRig) moveBuyer(line1, city, postal, taxID string) {
	r.t.Helper()
	if _, err := r.customers.UpsertBillingProfile(r.ctx, r.tenantID, domain.CustomerBillingProfile{
		CustomerID: r.custID, LegalName: "Buyer GmbH", AddressLine1: line1, City: city, PostalCode: postal, Country: "DE",
		TaxID: taxID, TaxIDType: "eu_vat", TaxStatus: domain.TaxStatusStandard, ProfileStatus: domain.BillingProfileReady,
	}); err != nil {
		r.t.Fatalf("billing profile: %v", err)
	}
}

// draft is an operator's draft with one line of 100.00.
func (r *finalizeRig) draft() domain.Invoice {
	r.t.Helper()
	d, err := r.svc.Create(r.ctx, r.tenantID, invoice.CreateInput{CustomerID: r.custID, Currency: "USD",
		LineItems: []invoice.LineItemInput{{Description: "Setup", Quantity: 1, UnitAmountCents: 10000}}})
	if err != nil {
		r.t.Fatalf("create draft: %v", err)
	}
	return d
}

// assertUntouched checks that the invoice is still the draft it was, its line
// included.
func (r *finalizeRig) assertUntouched(d domain.Invoice) {
	r.t.Helper()
	got, err := r.store.Get(r.ctx, r.tenantID, d.ID)
	if err != nil {
		r.t.Fatal(err)
	}
	lines, err := r.store.ListLineItems(r.ctx, r.tenantID, d.ID)
	if err != nil || len(lines) != 1 {
		r.t.Fatalf("lines: %+v, %v", lines, err)
	}
	if got.Status != domain.InvoiceDraft || got.TotalAmountCents != 10000 || got.TaxFacts != d.TaxFacts || !got.UpdatedAt.Equal(d.UpdatedAt) || lines[0].TaxAmountCents != 0 {
		r.t.Errorf("the invoice is %s, total %d, tax facts %+v, line tax %d; want the draft as it was", got.Status, got.TotalAmountCents, got.TaxFacts, lines[0].TaxAmountCents)
	}
}

// calculations counts the tax_calculations rows of the invoice.
func (r *finalizeRig) calculations(id string) int {
	r.t.Helper()
	var n int
	if err := r.db.WithTenantTx(r.ctx, r.tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(r.ctx, `SELECT count(*) FROM tax_calculations WHERE invoice_id = $1`, id).Scan(&n)
	}); err != nil {
		r.t.Fatal(err)
	}
	return n
}

// A second finalize runs while the first waits for its tax. When the second's
// tax fails, it is refused and writes nothing, so the first issues the invoice
// with its tax. When the second's tax works, the second issues it and the
// first is refused.
func TestFinalize_TwoAtOnce_OneIssuesTheInvoice(t *testing.T) {
	for name, secondFails := range map[string]bool{"the second's tax fails": true, "both have their tax": false} {
		t.Run(name, func(t *testing.T) {
			r := newFinalizeRig(t, "Finalize Two "+name)
			d := r.draft()
			var secondErr error
			r.tax.onCalculate = func() {
				if secondFails {
					r.tax.fail = errors.New("stripe tax: 503 service unavailable")
				}
				_, secondErr = r.svc.Finalize(r.ctx, r.tenantID, d.ID)
				r.tax.fail = nil
				if secondFails {
					r.assertUntouched(d)
				}
			}
			_, firstErr := r.svc.Finalize(r.ctx, r.tenantID, d.ID)

			if secondFails {
				if firstErr != nil || !errors.Is(secondErr, errs.ErrUnavailable) || errs.Code(secondErr) != "tax_provider_outage" {
					t.Errorf("first: %v, second: %v; want the first to issue it and the second a 503 tax_provider_outage", firstErr, secondErr)
				}
			} else if secondErr != nil || !errors.Is(firstErr, errs.ErrInvalidState) {
				t.Errorf("first: %v, second: %v; want the second to issue it and the first refused", firstErr, secondErr)
			}
			got, err := r.store.Get(r.ctx, r.tenantID, d.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != domain.InvoiceFinalized || got.TotalAmountCents != 11000 || got.AmountDueCents != 11000 || got.TaxAmountCents != 1000 {
				t.Errorf("the invoice is %s, total %d, due %d, tax %d; want finalized, 11000, 11000 and 1000", got.Status, got.TotalAmountCents, got.AmountDueCents, got.TaxAmountCents)
			}
		})
	}
}

// Stripe has answered with the tax and the transaction that issues the invoice
// fails. The draft is as it was, and only the calculation's row stays.
// Finalizing again makes a new calculation and issues the invoice with it.
func TestFinalize_TransactionFailsAfterTheTax_DraftUntouched(t *testing.T) {
	r := newFinalizeRig(t, "Finalize Tx Fails")
	d := r.draft()
	r.audit.fail = true
	if _, err := r.svc.Finalize(r.ctx, r.tenantID, d.ID); err == nil {
		t.Fatal("finalize succeeded although its transaction failed")
	}
	r.assertUntouched(d)
	if n := r.calculations(d.ID); n != 1 {
		t.Errorf("%d tax_calculations rows after the failure, want 1", n)
	}

	r.audit.fail = false
	got, err := r.svc.Finalize(r.ctx, r.tenantID, d.ID)
	if err != nil {
		t.Fatalf("finalize again: %v", err)
	}
	if got.Status != domain.InvoiceFinalized || got.TotalAmountCents != 11000 || got.TaxCalculationID != "taxcalc_2" || r.calculations(d.ID) != 2 {
		t.Errorf("finalized again: %s, total %d, calculation %s; want finalized, 11000, taxcalc_2", got.Status, got.TotalAmountCents, got.TaxCalculationID)
	}
	if len(r.committed) != 1 || r.committed[0] != "taxcalc_2" {
		t.Errorf("committed %v, want only taxcalc_2, the calculation on the invoice", r.committed)
	}
	if r.audit.total != int64(11000) {
		t.Errorf("the audit row records a total of %v, want 11000, tax included", r.audit.total)
	}
}

// The customer's address and tax ID change after the tax was worked out and
// before the invoice is issued. The invoice prints the ones it was taxed for.
func TestFinalize_AddressEditedDuringIt_PrintsTheOneTaxed(t *testing.T) {
	r := newFinalizeRig(t, "Finalize Address Edit")
	d := r.draft()
	r.tax.onCalculate = func() { r.moveBuyer("Neue Strasse 2", "Hamburg", "20095", "DE222222222") }
	got, err := r.svc.Finalize(r.ctx, r.tenantID, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	b := got.BillToSnapshot
	if b == nil || b.AddressLine1 != "Alte Strasse 1" || b.City != "Berlin" || b.PostalCode != "10115" || b.TaxID != "DE111111111" || got.TaxID != "DE111111111" {
		t.Errorf("the invoice prints %+v (tax_id %s), want the Berlin address and tax ID it was taxed for", b, got.TaxID)
	}
}
