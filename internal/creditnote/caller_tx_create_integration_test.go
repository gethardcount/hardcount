package creditnote_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestCreateUnderInvoiceLockDynamicTx_RollsBackWithCallerTx is the
// real-Postgres proof that a credit note created via
// CreateUnderInvoiceLockDynamicTx rides the CALLER's transaction (ADR-056), as
// every note issued as it is made does (issueNoteTx): when the caller rolls
// back (a later step in its tx fails) the credit note is gone too, and when
// it commits the note persists. The in-memory double can't model rollback;
// this proves it against real tx semantics.
func TestCreateUnderInvoiceLockDynamicTx_RollsBackWithCallerTx(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "CN Tx Atomicity")

	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_cntx", DisplayName: "CN Tx",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	now := time.Now().UTC()
	issued := now
	inv, err := invoice.NewPostgresStore(db).CreateWithLineItems(ctx, tenantID, domain.Invoice{
		CustomerID:         cust.ID,
		InvoiceNumber:      "INV-CNTX-1",
		Status:             domain.InvoiceFinalized,
		PaymentStatus:      domain.PaymentPending,
		Currency:           "USD",
		SubtotalCents:      10000,
		TotalAmountCents:   10000,
		AmountDueCents:     10000,
		BillingPeriodStart: now.Add(-30 * 24 * time.Hour),
		BillingPeriodEnd:   now,
		IssuedAt:           &issued,
	}, nil)
	if err != nil {
		t.Fatalf("create invoice: %v", err)
	}

	store := creditnote.NewPostgresStore(db)
	numbers := tenant.NewSettingsStore(db)
	build := func(existing []domain.CreditNote) (domain.CreditNote, []domain.CreditNoteLineItem, error) {
		return domain.CreditNote{
			InvoiceID:     inv.ID,
			CustomerID:    cust.ID,
			Status:        domain.CreditNoteDraft,
			Reason:        "order_change",
			SubtotalCents: 5000,
			TotalCents:    5000,
			Currency:      "USD",
			RefundStatus:  domain.RefundNone,
		}, nil, nil
	}

	// --- Rollback path: the draft must NOT survive the caller's rollback. ---
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	cn, err := store.CreateUnderInvoiceLockDynamicTx(ctx, tx, tenantID, inv.ID, numbers, build)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("create under invoice lock tx: %v", err)
	}
	// Uncommitted: a read on the pool (a separate connection) must not see it.
	if pre, err := store.List(ctx, creditnote.ListFilter{TenantID: tenantID, InvoiceID: inv.ID}); err != nil {
		t.Fatalf("list pre-commit: %v", err)
	} else if len(pre) != 0 {
		t.Errorf("pre-commit pool read sees %d notes, want 0 (draft must be invisible until commit)", len(pre))
	}
	// Mirror the caller's deferred rollback when a later in-tx step fails.
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	after, err := store.List(ctx, creditnote.ListFilter{TenantID: tenantID, InvoiceID: inv.ID})
	if err != nil {
		t.Fatalf("list after rollback: %v", err)
	}
	if len(after) != 0 {
		t.Fatalf("after rollback: %d notes survive, want 0 — the draft create (id %s) must roll back with the caller's tx", len(after), cn.ID)
	}

	// --- Commit path (positive control): the same call DOES persist on commit. ---
	tx2, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin tx2: %v", err)
	}
	committed, err := store.CreateUnderInvoiceLockDynamicTx(ctx, tx2, tenantID, inv.ID, numbers, build)
	if err != nil {
		_ = tx2.Rollback()
		t.Fatalf("create under invoice lock tx2: %v", err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatalf("commit tx2: %v", err)
	}
	got, err := store.Get(ctx, tenantID, committed.ID)
	if err != nil {
		t.Fatalf("get committed: %v", err)
	}
	if got.Status != domain.CreditNoteDraft {
		t.Errorf("committed status: got %q, want draft", got.Status)
	}
}
