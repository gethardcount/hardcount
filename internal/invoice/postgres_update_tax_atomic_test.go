package invoice_test

import (
	"context"
	"errors"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestUpdateTaxAtomic_RejectsNonDraft is the symmetric counterpart to
// TestAddLineItemAtomicAudited_RejectsNonDraft: the draft-only invariant is
// re-asserted inside the locking tx (the SELECT ... FOR UPDATE in
// UpdateTaxAtomic), so a caller cannot stamp tax onto a finalized invoice —
// even if it raced a concurrent Finalize. Tax is mutable while a draft and
// frozen once finalized; this pins that the store guards it, not just the
// engine layer.
func TestUpdateTaxAtomic_RejectsNonDraft(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)

	store := invoice.NewPostgresStore(db)
	tenantID := testutil.CreateTestTenant(t, db, "UpdateTax NonDraft")
	invID := seedDraftInvoice(t, db, tenantID)

	if _, err := store.Finalize(ctx, tenantID, invID, nil, nil); err != nil {
		t.Fatalf("finalize invoice: %v", err)
	}

	_, err := store.UpdateTaxAtomic(ctx, tenantID, invID, domain.InvoiceTaxRetryUpdate{
		TaxFacts:         domain.TaxFacts{TaxAmountCents: 100, TaxStatus: domain.InvoiceTaxOK},
		TotalAmountCents: 600,
		SubtotalCents:    500,
	}, nil)
	if err == nil {
		t.Fatal("expected error updating tax on finalized invoice, got nil")
	}
	// The store raises the draft-only invariant as a typed InvalidState error,
	// not a generic SQL failure.
	if !errors.Is(err, errs.ErrInvalidState) {
		t.Fatalf("expected ErrInvalidState (draft-only rejection), got %v", err)
	}
}
