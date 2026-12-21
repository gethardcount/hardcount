package billing_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tax"
	"github.com/gethardcount/hardcount/internal/tenant"
)

// With a tax provider on, prepaid credit is taxed once: when it is bought,
// on the top-up, and never on the usage invoices it pays (ADR-078's
// 2026-12-09 amendment).

// setManualTax turns on the manual provider at a flat rate for the tenant.
func setManualTax(t *testing.T, ctx context.Context, settings *tenant.SettingsStore, tenantID string, rate float64) {
	t.Helper()
	if _, err := settings.Update(ctx, tenantID, func(ts *domain.TenantSettings) error {
		ts.TaxProvider = "manual"
		ts.TaxRate = rate
		ts.TaxName = "VAT"
		return nil
	}); err != nil {
		t.Fatalf("update settings: %v", err)
	}
}

// buyTopup creates a top-up selling grantCents of credit for priceCents and
// records its payment, which issues it and grants the credit. svc's store
// needs a commit funder and an invoice numberer.
func buyTopup(t *testing.T, ctx context.Context, svc *invoice.Service, tenantID, customerID string, priceCents, grantCents int64) domain.Invoice {
	t.Helper()
	draft, err := svc.Create(ctx, tenantID, invoice.CreateInput{
		CustomerID: customerID,
		Currency:   "USD",
		LineItems: []invoice.AddLineItemInput{{
			Description: "Prepaid credit", Quantity: 1,
			UnitAmountCents: priceCents, CommitGrantedCents: &grantCents,
		}},
	})
	if err != nil {
		t.Fatalf("create top-up: %v", err)
	}
	paid, err := svc.RecordOfflinePayment(ctx, tenantID, draft.ID, "Wire")
	if err != nil {
		t.Fatalf("record the top-up's payment: %v", err)
	}
	return paid
}

func newUnusedCreditRefundService(db *postgres.DB, invStore *invoice.PostgresStore, creditSvc *credit.Service, settings *tenant.SettingsStore) *creditnote.Service {
	cnStore := creditnote.NewPostgresStore(db)
	svc := creditnote.NewService(cnStore, invStore, nil, &cnGrantAdapter{creditSvc})
	svc.SetNumberGenerator(settings)
	svc.SetUnbilledUsageReader(noUnbilledUsage{})
	svc.SetStripeRefundRecording(cnStore, invStore, nil)
	return svc
}

// noUnbilledUsage is the unbilled usage these refunds count: none, since no
// refund here runs while usage waits to be invoiced.
type noUnbilledUsage struct{}

func (noUnbilledUsage) UnbilledUsage(context.Context, string, string) (map[string]int64, error) {
	return nil, nil
}

// TestCommitTax_PurchaseTaxed_UsageUntaxed_E2E: manual tax at 10%. The
// customer pays $90 plus $9 of tax for $100 of credit, then uses $20 of
// metered calls (billed by the real cycle close). The only tax is the $9 on
// the price paid. Refunding the unused $80 of credit gives back 80% of the
// payment, tax included.
func TestCommitTax_PurchaseTaxed_UsageUntaxed_E2E(t *testing.T) {
	lf := newLiveFixture(t, "Commit Tax Once", 0)
	ctx := lf.ctx
	setManualTax(t, ctx, lf.settings, lf.tenantID, 10)
	lf.engine.SetTaxCalculationStore(tax.NewPostgresStore(lf.db))

	// Wired as the router wires it: the engine taxes a top-up at its create,
	// and its payment numbers it and grants the credit in its transaction.
	lf.invStore.SetCommitFunder(lf.creditSvc)
	lf.invStore.SetInvoiceNumberer(lf.settings)
	invSvc := invoice.NewService(lf.invStore, clock.Real(), lf.settings)
	invSvc.SetTopupTaxer(lf.engine)

	// 1. The purchase carries the tax, on the price paid.
	purchase := buyTopup(t, ctx, invSvc, lf.tenantID, lf.customerID, 9000, 10000)
	if purchase.TaxStatus != domain.InvoiceTaxOK || purchase.SubtotalCents != 9000 || purchase.TaxAmountCents != 900 || purchase.TotalAmountCents != 9900 || purchase.AmountPaidCents != 9900 {
		t.Fatalf("top-up status/subtotal/tax/total/paid = %s/%d/%d/%d/%d, want ok/9000/900/9900/9900",
			purchase.TaxStatus, purchase.SubtotalCents, purchase.TaxAmountCents, purchase.TotalAmountCents, purchase.AmountPaidCents)
	}
	lines, err := lf.invStore.ListLineItems(ctx, lf.tenantID, purchase.ID)
	if err != nil || len(lines) != 1 {
		t.Fatalf("commit lines: %v, %+v", err, lines)
	}
	if lines[0].TaxAmountCents != 900 || lines[0].TotalAmountCents != 9900 || *lines[0].CommitGrantedCents != 10000 {
		t.Errorf("commit line tax/total/credit = %d/%d/%d, want 900/9900/10000", lines[0].TaxAmountCents, lines[0].TotalAmountCents, *lines[0].CommitGrantedCents)
	}
	var linked int
	if err := lf.db.WithTenantTx(ctx, lf.tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT count(*) FROM tax_calculations WHERE invoice_id = $1`, purchase.ID).Scan(&linked)
	}); err != nil || linked != 1 {
		t.Errorf("tax calculations linked to the top-up = %d (%v), want 1", linked, err)
	}
	if bal := lf.balance(t); bal != 10000 {
		t.Fatalf("credit after the purchase = %d, want 10000", bal)
	}

	// 2. The usage carries no tax, and the credit pays it in full.
	lf.insertUsage(t, lf.meterID, 2000, lf.cycleStart.Add(time.Hour)) // 2000 calls × 1¢
	if n := lf.closeEveryPeriod(t); n != 1 {
		t.Fatalf("cycle close made %d invoices, want 1", n)
	}
	var usageInv domain.Invoice
	for _, inv := range lf.listInvoices(t, ctx) {
		if inv.SubscriptionID == lf.subID {
			usageInv = inv
		}
	}
	if usageInv.ID == "" {
		t.Fatal("no usage invoice after the cycle close")
	}
	if usageInv.SubtotalCents != 2000 || usageInv.TaxAmountCents != 0 || usageInv.TotalAmountCents != 2000 {
		t.Fatalf("usage invoice subtotal/tax/total = %d/%d/%d, want 2000/0/2000", usageInv.SubtotalCents, usageInv.TaxAmountCents, usageInv.TotalAmountCents)
	}
	if usageInv.CreditsAppliedCents != 2000 || usageInv.AmountDueCents != 0 {
		t.Errorf("usage invoice credits applied/due = %d/%d, want 2000/0", usageInv.CreditsAppliedCents, usageInv.AmountDueCents)
	}
	if bal := lf.balance(t); bal != 8000 {
		t.Errorf("credit after the usage invoice = %d, want 8000", bal)
	}

	// 3. Refunding the unused credit gives back its share of the payment,
	// tax included: 8000 of 10000 credit is 80% of 9900.
	cn, err := newUnusedCreditRefundService(lf.db, lf.invStore, lf.creditSvc, lf.settings).RefundUnusedCredit(ctx, lf.tenantID, creditnote.UnusedCreditRefundInput{
		InvoiceID: purchase.ID, AllUnusedCredit: true, Reason: "unused credit",
	})
	if err != nil {
		t.Fatalf("unused credit refund: %v", err)
	}
	if cn.TotalCents != 7920 || cn.TaxAmountCents != 720 || cn.SubtotalCents != 7200 {
		t.Errorf("refund total/tax/subtotal = %d/%d/%d, want 7920/720/7200", cn.TotalCents, cn.TaxAmountCents, cn.SubtotalCents)
	}
}
