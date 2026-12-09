package billing_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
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
// a provider outage: the row the tax_retry sweep lists and a retry taxes.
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

func (r *oneTxRig) count(query string, args ...any) int {
	r.t.Helper()
	var n int
	if err := r.db.WithTenantTx(r.ctx, r.tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(r.ctx, query, args...).Scan(&n)
	}); err != nil {
		r.t.Fatalf("count: %v", err)
	}
	return n
}

// finalizeTrail counts what a finalize leaves: finalize audit rows and
// invoice.finalized events.
func (r *oneTxRig) finalizeTrail(id string) (auditRows, events int) {
	r.t.Helper()
	auditRows = r.count(`SELECT count(*) FROM audit_log WHERE resource_id = $1 AND action = $2`, id, domain.AuditActionFinalize)
	events = r.count(`SELECT count(*) FROM webhook_outbox WHERE event_type = $1 AND payload->'invoice'->>'id' = $2`, domain.EventInvoiceFinalized, id)
	return auditRows, events
}

// These tests drive a tax retry through the real engine, invoice service and
// store against real Postgres, with a tax provider whose calculation can run
// a step of the test's choosing. A retry writes the tax and leaves the draft
// for the operator to finalize.

// TestRetryTax_CancelledDuringCommit_TheTaxStands: the request is cancelled
// while the tax write's COMMIT is in flight. The write runs on a ctx the
// caller cannot cancel, so the commit stands and is reported as such:
// RetryTax returns the taxed draft.
//
// Mutation: build the write's ctx without run.Detach, and the cut commit
// returns context canceled.
func TestRetryTax_CancelledDuringCommit_TheTaxStands(t *testing.T) {
	r := newOneTxRig(t, "P129 Commit Cut")
	d := r.draft("P129-CUT-1")
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	r.invoices.cancelRequest = cancel

	out, err := r.svc.RetryTax(ctx, r.tenantID, d.ID)
	if err != nil {
		t.Fatalf("RetryTax: %v; want nil, the commit applied", err)
	}
	got := r.get(d.ID)
	if got.Status != domain.InvoiceDraft || got.TaxStatus != domain.InvoiceTaxOK || out.TaxStatus != domain.InvoiceTaxOK {
		t.Errorf("status = %s, tax_status = %s (returned %s); want a draft with tax ok", got.Status, got.TaxStatus, out.TaxStatus)
	}
}

// TestRetryTax_CancelledDuringCalculation_WritesNothing: a caller cancelled
// while Stripe Tax calculates writes nothing and counts no try. The write
// runs on a ctx the caller cannot cancel, so the engine checks the caller's
// ctx first.
//
// Mutation: drop the ctx.Err check, and the cancelled call writes the tax.
func TestRetryTax_CancelledDuringCalculation_WritesNothing(t *testing.T) {
	r := newOneTxRig(t, "P129 Calc Cancelled")
	d := r.draft("P129-CALC-1")
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	r.tax.onCalculate = func(context.Context) { cancel() }

	if _, err := r.svc.RetryTax(ctx, r.tenantID, d.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("RetryTax error = %v, want context canceled", err)
	}
	got := r.get(d.ID)
	if got.Status != domain.InvoiceDraft || got.TaxStatus != domain.InvoiceTaxPending || got.TaxRetryCount != 0 || got.TaxNextRetryAt != nil {
		t.Errorf("status = %s, tax_status = %s, tries = %d, next = %v; want the row unchanged", got.Status, got.TaxStatus, got.TaxRetryCount, got.TaxNextRetryAt)
	}
}

// TestRetryTax_FinalizedDuringTheCalculation_AnswersConflict: the operator
// finalizes the draft while a retry (the tax_retry sweep, or a fan-out) is
// calculating. The retry's write finds the invoice finalized and is refused
// with a 409, the answer the engine's own draft check gives a moment
// earlier. The finalize is the only one: one invoice.finalized, one finalize
// audit row, one Stripe Tax commit, and the finalize's tax stays.
func TestRetryTax_FinalizedDuringTheCalculation_AnswersConflict(t *testing.T) {
	r := newOneTxRig(t, "P129 Rival")
	d := r.draft("P129-RIVAL-1")
	var finalized domain.Invoice
	r.tax.onCalculate = func(context.Context) {
		var err error
		if finalized, err = r.svc.Finalize(r.ctx, r.tenantID, d.ID); err != nil {
			t.Errorf("rival Finalize: %v", err)
		}
	}

	_, err := r.svc.RetryTax(r.ctx, r.tenantID, d.ID)
	if !errors.Is(err, errs.ErrInvalidState) {
		t.Fatalf("RetryTax error = %v, want an invalid-state refusal (409): the operator finalized the invoice", err)
	}
	got := r.get(d.ID)
	if got.Status != domain.InvoiceFinalized || got.TaxCalculationID == "" || got.TaxCalculationID != finalized.TaxCalculationID {
		t.Errorf("status = %s, calculation %q (finalize's %q); want the finalize's", got.Status, got.TaxCalculationID, finalized.TaxCalculationID)
	}
	if a, e := r.finalizeTrail(d.ID); a != 1 || e != 1 {
		t.Errorf("%d finalize audit rows, %d invoice.finalized; want 1 and 1", a, e)
	}
	if len(r.committer.commits) != 1 {
		t.Errorf("Stripe Tax commits = %d, want 1 (the finalize's)", len(r.committer.commits))
	}
}
