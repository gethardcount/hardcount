package billing_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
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

// hookedTax is a Stripe Tax stand-in: the manual provider's arithmetic, a
// calculation id per call, and onCalculate run inside each calculation.
type hookedTax struct {
	tax.Provider
	calls       int
	onCalculate func(ctx context.Context)
}

func (p *hookedTax) Name() string { return "stripe_tax" }

func (p *hookedTax) Calculate(ctx context.Context, req tax.Request) (*tax.Result, error) {
	p.calls++
	res, err := p.Provider.Calculate(ctx, req)
	if err != nil {
		return nil, err
	}
	res.CalculationID = fmt.Sprintf("taxcalc_p129_%d", p.calls)
	if f := p.onCalculate; f != nil {
		p.onCalculate = nil
		f(ctx)
	}
	return res, nil
}

// recordingCommitter is the invoice service's Stripe Tax commit: it records
// the commits a finalize's steps make.
type recordingCommitter struct{ commits []string }

func (c *recordingCommitter) CommitTax(_ context.Context, _, invoiceID, _ string) error {
	c.commits = append(c.commits, invoiceID)
	return nil
}

// cutCommitInvoices is the engine's invoice store with the commit-cut seam:
// after a successful UpdateTaxAtomic it cancels the caller's request and, if
// the ctx the write ran on is now done, returns context.Canceled. That is
// pgx committing on the transaction's ctx (stdlib Commit uses the BeginTx
// ctx), emulated at the store.
type cutCommitInvoices struct {
	*invoiceStoreAdapter
	cancelRequest context.CancelFunc
}

func (s *cutCommitInvoices) UpdateTaxAtomic(ctx context.Context, tenantID, invoiceID string, update domain.InvoiceTaxRetryUpdate, lines []domain.InvoiceLineItem) (domain.Invoice, error) {
	inv, err := s.invoiceStoreAdapter.UpdateTaxAtomic(ctx, tenantID, invoiceID, update, lines)
	if err != nil || s.cancelRequest == nil {
		return inv, err
	}
	s.cancelRequest()
	if ctx.Err() != nil {
		return domain.Invoice{}, context.Canceled
	}
	return inv, nil
}

type oneTxRig struct {
	t         *testing.T
	ctx       context.Context
	db        *postgres.DB
	tenantID  string
	custID    string
	store     *invoice.PostgresStore
	invoices  *cutCommitInvoices
	engine    *billing.Engine
	svc       *invoice.Service
	tax       *hookedTax
	committer *recordingCommitter
}

func newOneTxRig(t *testing.T, name string) *oneTxRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, name)
	customers := customer.NewPostgresStore(db)
	cust, err := customers.Create(ctx, tenantID, domain.Customer{ExternalID: "cus_p129", DisplayName: "P129 Buyer"})
	if err != nil {
		t.Fatalf("customer: %v", err)
	}
	settings := tenant.NewSettingsStore(db)
	store := invoice.NewPostgresStore(db)
	store.SetOutboxEnqueuer(webhook.NewOutboxStore(db))
	invs := &cutCommitInvoices{invoiceStoreAdapter: &invoiceStoreAdapter{store}}
	subs := subscription.NewPostgresStore(db)
	ht := &hookedTax{Provider: tax.NewManualProvider(10, "VAT")}
	engine := billing.NewEngine(
		&subStoreAdapter{subs}, &usageStoreAdapter{usage.NewPostgresStore(db)},
		&pricingStoreAdapter{store: pricing.NewPostgresStore(db)}, invs,
		credit.NewService(credit.NewPostgresStore(db)), settings, testPaymentSetupsNoPM{}, testChargerSentinel{},
		clock.Real(), customers,
	)
	engine.SetTaxProviderResolver(fixedTaxResolver{ht})
	committer := &recordingCommitter{}
	svc := invoice.NewService(store, clock.Real(), settings)
	svc.SetTaxRetrier(engine)
	svc.SetTaxCommitter(committer)
	svc.SetAuditLogger(audit.NewLogger(db))
	return &oneTxRig{t: t, ctx: ctx, db: db, tenantID: tenantID, custID: cust.ID,
		store: store, invoices: invs, engine: engine, svc: svc, tax: ht, committer: committer}
}

// draft seeds an operator's draft whose Stripe Tax calculation is parked on
// a provider outage: the row a finalize taxes again.
func (r *oneTxRig) draft(num string) domain.Invoice {
	r.t.Helper()
	now := time.Now().UTC()
	d, err := r.store.CreateWithLineItems(r.ctx, r.tenantID, domain.Invoice{
		CustomerID: r.custID, InvoiceNumber: num, Status: domain.InvoiceDraft, PaymentStatus: domain.PaymentPending,
		BillingReason: domain.BillingReasonManual, Currency: "USD",
		SubtotalCents: 10000, TotalAmountCents: 10000, AmountDueCents: 10000,
		BillingPeriodStart: now.AddDate(0, -1, 0), BillingPeriodEnd: now,
		TaxFacts: domain.TaxFacts{TaxProvider: "stripe_tax", TaxStatus: domain.InvoiceTaxPending, TaxErrorCode: "provider_outage"},
	}, []domain.InvoiceLineItem{{
		LineType: domain.LineTypeBaseFee, Description: "Pro", Quantity: 1,
		UnitAmountCents: 10000, AmountCents: 10000, TotalAmountCents: 10000,
	}})
	if err != nil {
		r.t.Fatalf("seed draft: %v", err)
	}
	return d
}

func (r *oneTxRig) get(id string) domain.Invoice {
	r.t.Helper()
	inv, err := r.store.Get(r.ctx, r.tenantID, id)
	if err != nil {
		r.t.Fatalf("get: %v", err)
	}
	return inv
}

// These tests drive the tax a finalize works out (ComputeTaxForInvoice)
// through the real engine and store against real Postgres, with a tax
// provider whose calculation can run a step of the test's choosing.

// TestComputeTax_CancelledDuringCommit_TheTaxStands: the request is cancelled
// while the tax write's COMMIT is in flight. The write runs on a ctx the
// caller cannot cancel, so the commit stands and is reported as such:
// ComputeTaxForInvoice returns the taxed draft.
//
// Mutation: build the write's ctx without run.Detach, and the cut commit
// returns context canceled.
func TestComputeTax_CancelledDuringCommit_TheTaxStands(t *testing.T) {
	r := newOneTxRig(t, "P129 Commit Cut")
	d := r.draft("P129-CUT-1")
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	r.invoices.cancelRequest = cancel

	out, err := r.engine.ComputeTaxForInvoice(ctx, r.tenantID, d.ID)
	if err != nil {
		t.Fatalf("ComputeTaxForInvoice: %v; want nil, the commit applied", err)
	}
	got := r.get(d.ID)
	if got.Status != domain.InvoiceDraft || got.TaxStatus != domain.InvoiceTaxOK || out.TaxStatus != domain.InvoiceTaxOK {
		t.Errorf("status = %s, tax_status = %s (returned %s); want a draft with tax ok", got.Status, got.TaxStatus, out.TaxStatus)
	}
}

// TestComputeTax_CancelledDuringCalculation_WritesNothing: a caller cancelled
// while Stripe Tax calculates writes nothing and counts no try. The write
// runs on a ctx the caller cannot cancel, so the engine checks the caller's
// ctx first.
//
// Mutation: drop the ctx.Err check, and the cancelled call writes the tax.
func TestComputeTax_CancelledDuringCalculation_WritesNothing(t *testing.T) {
	r := newOneTxRig(t, "P129 Calc Cancelled")
	d := r.draft("P129-CALC-1")
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	r.tax.onCalculate = func(context.Context) { cancel() }

	if _, err := r.engine.ComputeTaxForInvoice(ctx, r.tenantID, d.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("ComputeTaxForInvoice error = %v, want context canceled", err)
	}
	got := r.get(d.ID)
	if got.Status != domain.InvoiceDraft || got.TaxStatus != domain.InvoiceTaxPending || got.TaxRetryCount != 0 || got.TaxNextRetryAt != nil {
		t.Errorf("status = %s, tax_status = %s, tries = %d, next = %v; want the row unchanged", got.Status, got.TaxStatus, got.TaxRetryCount, got.TaxNextRetryAt)
	}
}
