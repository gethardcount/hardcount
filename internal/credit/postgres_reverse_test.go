package credit_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestReverseForInvoiceTx_SecondReversalRefused reproduces the
// double-credit bug caught in the 2026-06 backend audit: voiding an
// invoice and then reversing it again (a retry of the void) re-summed the
// untouched usage rows and
// re-granted the full applied amount, crediting the customer twice.
//
// The fix stamps each reversal grant with source_invoice_reversal_id
// and enforces one-reversal-per-invoice via the partial unique index
// idx_credit_ledger_reversal_dedup (migration 0106). A second
// ReverseForInvoiceTx hits the index. The conflict aborts the caller's tx,
// so the call must return the error (code "credit_reversal_source_taken")
// and not (0, nil): a caller told "nothing to reverse" would carry on with
// an aborted tx and fail later with an unrelated error.
func TestReverseForInvoiceTx_SecondReversalRefused(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)

	creditStore := credit.NewPostgresStore(db)
	svc := credit.NewService(creditStore)
	invoiceStore := invoice.NewPostgresStore(db)
	tenantID := testutil.CreateTestTenant(t, db, "Reverse Idempotent")

	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_reverse_idem", DisplayName: "Reverse Idem",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	// Grant $100, then apply $40 to an invoice — leaves $60 balance and a
	// usage entry of -$40 linked to the invoice.
	if _, err := svc.Grant(ctx, tenantID, credit.GrantInput{
		Currency:   "USD",
		CustomerID: cust.ID, AmountCents: 10000, Description: "seed",
	}); err != nil {
		t.Fatalf("grant: %v", err)
	}

	now := time.Now().UTC()
	dueAt := now.Add(7 * 24 * time.Hour)
	issuedAt := now
	inv, err := testutil.CreateInvoice(ctx, invoiceStore, tenantID, domain.Invoice{
		BillingReason:      domain.BillingReasonSubscriptionCancel,
		CustomerID:         cust.ID,
		InvoiceNumber:      fmt.Sprintf("REVERSE-%d", invoiceSeq.Add(1)),
		Status:             domain.InvoiceFinalized,
		PaymentStatus:      domain.PaymentPending,
		Currency:           "USD",
		SubtotalCents:      4000,
		TotalAmountCents:   4000,
		AmountDueCents:     4000,
		BillingPeriodStart: now,
		BillingPeriodEnd:   now.Add(30 * 24 * time.Hour),
		IssuedAt:           &issuedAt,
		DueAt:              &dueAt,
	}, nil)
	if err != nil {
		t.Fatalf("create invoice: %v", err)
	}

	applied, err := svc.ApplyToInvoice(ctx, tenantID, cust.ID, inv.ID, 4000)
	if err != nil {
		t.Fatalf("ApplyToInvoice: %v", err)
	}
	if applied != 4000 {
		t.Fatalf("applied: got %d, want 4000", applied)
	}

	balAfterApply, err := testutil.BalanceUSD(svc.GetBalance(ctx, tenantID, cust.ID))
	if err != nil {
		t.Fatalf("get balance after apply: %v", err)
	}
	if balAfterApply.BalanceCents != 6000 {
		t.Fatalf("balance after apply: got %d, want 6000 ($100 - $40)", balAfterApply.BalanceCents)
	}

	// First reversal: invoice voided. Credits the $40 back → balance $100.
	tx1, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin first tx: %v", err)
	}
	reversed, err := svc.ReverseForInvoiceTx(ctx, tx1, tenantID, cust.ID, inv.ID, "INV-001")
	if err != nil {
		_ = tx1.Rollback()
		t.Fatalf("first ReverseForInvoiceTx: %v", err)
	}
	if err := tx1.Commit(); err != nil {
		t.Fatalf("commit first tx: %v", err)
	}
	if reversed.ReturnedCents != 4000 || reversed.RestoredCents != 4000 {
		t.Errorf("first reversal: %+v, want 4000 returned, all of it restored to the grant", reversed)
	}

	balAfterFirst, err := testutil.BalanceUSD(svc.GetBalance(ctx, tenantID, cust.ID))
	if err != nil {
		t.Fatalf("get balance after first reversal: %v", err)
	}
	if balAfterFirst.BalanceCents != 10000 {
		t.Fatalf("balance after first reversal: got %d, want 10000 ($60 + $40 reversed)", balAfterFirst.BalanceCents)
	}

	// Second reversal of the same invoice. Before the 0106 index this
	// re-granted another $40 (balance $140). Now the index refuses it, and
	// the refusal must reach the caller, because its tx is aborted.
	tx2, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin second tx: %v", err)
	}
	reversedAgain, err := svc.ReverseForInvoiceTx(ctx, tx2, tenantID, cust.ID, inv.ID, "INV-001")
	_ = tx2.Rollback()
	if !errors.Is(err, errs.ErrAlreadyExists) || errs.Code(err) != "credit_reversal_source_taken" {
		t.Fatalf("second ReverseForInvoiceTx: (%+v, %v), want already-exists credit_reversal_source_taken", reversedAgain, err)
	}
	if reversedAgain != (domain.CreditReturn{}) {
		t.Errorf("second reversal: got %+v, want nothing", reversedAgain)
	}

	balAfterSecond, err := testutil.BalanceUSD(svc.GetBalance(ctx, tenantID, cust.ID))
	if err != nil {
		t.Fatalf("get balance after second reversal: %v", err)
	}
	if balAfterSecond.BalanceCents != 10000 {
		t.Errorf("balance after second reversal: got %d, want 10000 (no double-credit)", balAfterSecond.BalanceCents)
	}

	// Exactly one reversal grant exists for this invoice.
	tx, err := db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin bypass tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	var reversalGrants int
	if err := tx.QueryRow(`
		SELECT count(*) FROM customer_credit_ledger
		WHERE source_invoice_reversal_id = $1
	`, inv.ID).Scan(&reversalGrants); err != nil {
		t.Fatalf("count reversal grants: %v", err)
	}
	if reversalGrants != 1 {
		t.Errorf("reversal grants for invoice: got %d, want 1", reversalGrants)
	}
}
