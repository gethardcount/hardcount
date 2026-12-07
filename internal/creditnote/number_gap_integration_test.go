package creditnote_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// A credit note created on a caller's transaction that rolls back (the
// linked-refund path, when its issue on the same transaction fails) must give
// its number back: the next credit note takes the same number, so the
// tenant's sequence has no gap.
func TestCreditNoteNumber_RolledBackCreateLeavesNoGap(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "CN Number Gap")
	_, inv := seedInvoiceForCN(t, db, tenantID, "number-gap", domain.InvoicePaid, domain.PaymentSucceeded, "pi_number_gap")

	store := creditnote.NewPostgresStore(db)
	settings := tenant.NewSettingsStore(db)
	svc := creditnote.NewService(store, invoice.NewPostgresStore(db), nil)
	svc.SetNumberGenerator(settings)
	linkRefund(svc, db, "re_number_gap", "pi_number_gap", 100)

	tx, err := store.BeginTx(ctx, tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	rolledBack, err := store.CreateUnderInvoiceLockTxAudited(ctx, tx, tenantID, inv.ID, nil,
		func(lockTx *sql.Tx, _ []domain.CreditNote) (domain.CreditNote, error) {
			number, err := settings.NextCreditNoteNumberTx(ctx, lockTx, tenantID)
			return domain.CreditNote{
				InvoiceID: inv.ID, CustomerID: inv.CustomerID, CreditNoteNumber: number,
				Status: domain.CreditNoteDraft, Reason: "order_change",
				SubtotalCents: 100, TotalCents: 100, Currency: "USD", RefundStatus: domain.RefundNone,
			}, err
		}, nil)
	if err != nil {
		t.Fatalf("create on the caller's tx: %v", err)
	}
	postgres.Rollback(tx)

	kept, err := svc.Create(ctx, tenantID, creditnote.CreateInput{
		InvoiceID: inv.ID, Reason: "order_change", AutoIssue: true, RefundAmountCents: 100, StripeRefundID: "re_number_gap",
		Lines: []creditnote.CreditLineInput{{Description: "over-billed seat", Quantity: 1, UnitAmountCents: 100}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if kept.CreditNoteNumber != rolledBack.CreditNoteNumber {
		t.Fatalf("number after a rolled-back create = %s, want %s reused (a gap was left)", kept.CreditNoteNumber, rolledBack.CreditNoteNumber)
	}
}
