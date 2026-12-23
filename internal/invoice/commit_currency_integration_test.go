package invoice_test

import (
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/testutil"

	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// T5 (unused credit refund): the take-back row and its credit.commit_retired
// event carry the commit grant's currency, which is the funding invoice's
// (ADR-129).
func TestUnusedCreditRefund_TakeBackCarriesTheGrantCurrency(t *testing.T) {
	h, ctx := newCommitHarness(t, "Unused Credit Refund Currency")
	inv := h.createTopup(t, ctx, "EUR", 9000, 10000)
	payOffline(t, h, ctx, inv.ID)
	target, err := testutil.CreateInvoice(ctx, invoice.NewPostgresStore(h.db), h.tenantID, domain.Invoice{
		CustomerID: h.custID, InvoiceNumber: "HC-REFUND-EUR-DRAIN", BillingReason: domain.BillingReasonThreshold,
		Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending,
		Currency: "EUR", SubtotalCents: 4000, TotalAmountCents: 4000, AmountDueCents: 4000,
		BillingPeriodStart: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		BillingPeriodEnd:   time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
	}, nil)
	if err != nil {
		t.Fatalf("seed EUR drain target: %v", err)
	}
	if applied, err := credit.NewPostgresStore(h.db).ApplyToInvoiceAtomic(ctx, h.tenantID, h.custID, target.ID, "drain", 4000, time.Now().UTC()); err != nil || applied != 4000 {
		t.Fatalf("drain = %d, %v; want 4000", applied, err)
	}

	if _, err := newUnusedCreditRefundCNService(h).RefundUnusedCredit(ctx, h.tenantID, creditnote.UnusedCreditRefundInput{
		InvoiceID: inv.ID, AllUnusedCredit: true, Reason: "customer churned",
	}); err != nil {
		t.Fatalf("refund: %v", err)
	}

	tx, err := h.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var rowCcy, eventCcy string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(currency, '') FROM customer_credit_ledger
		WHERE metadata->>'reason' = 'commit_refund_retire' AND metadata->>'funding_invoice_id' = $1`, inv.ID).Scan(&rowCcy); err != nil {
		t.Fatalf("read the take-back row: %v", err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(payload->'credit_balance'->>'currency', '') FROM webhook_outbox
		WHERE tenant_id = $1 AND event_type = $2`, h.tenantID, domain.EventCreditCommitRetired).Scan(&eventCcy); err != nil {
		t.Fatalf("read commit_retired event: %v", err)
	}
	if rowCcy != "EUR" {
		t.Errorf("take-back row currency %q, want EUR", rowCcy)
	}
	if eventCcy != "EUR" {
		t.Errorf("credit.commit_retired payload currency %q, want EUR", eventCcy)
	}
}
