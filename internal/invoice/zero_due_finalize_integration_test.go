package invoice_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestManualFinalize_ZeroDue_SettlesPaid_E2E pins Service.CollectFromCredit,
// which the operator "Collect payment" action uses on an invoice with nothing
// due. (Finalize itself now collects through the billing engine's collector,
// ADR-116; billing's TestManualFinalize_CollectsThroughTheEngine_E2E covers
// that path.) Against Postgres: the invoice must land PAID, through the
// store's zero-due settle (finalized-only, tax ok) with real column defaults,
// not strand finalized/payment_pending as a permanently-overdue attention
// item (ADR-066 class; the manual writer's T12).
func TestManualFinalize_ZeroDue_SettlesPaid_E2E(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Zero Due Corp")

	store := invoice.NewPostgresStore(db)
	svc := invoice.NewService(store, clock.Real(), tenant.NewSettingsStore(db))

	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_zero_1", DisplayName: "Zero Due",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	draft, err := svc.Create(ctx, tenantID, invoice.CreateInput{CustomerID: cust.ID})
	if err != nil {
		t.Fatalf("create empty manual invoice: %v", err)
	}
	if draft.AmountDueCents != 0 || draft.Status != domain.InvoiceDraft {
		t.Fatalf("seed expectations: due=%d status=%s, want 0/draft", draft.AmountDueCents, draft.Status)
	}

	finalized, err := svc.Finalize(ctx, tenantID, draft.ID)
	if err != nil {
		t.Fatalf("finalize empty draft: %v", err)
	}
	if finalized.Status != domain.InvoiceFinalized {
		t.Fatalf("finalize: status=%s, want finalized", finalized.Status)
	}

	settled, err := svc.CollectFromCredit(ctx, tenantID, finalized.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("CollectFromCredit: %v", err)
	}
	if settled.Status != domain.InvoicePaid || settled.PaymentStatus != domain.PaymentSucceeded {
		t.Errorf("settled = %s/%s, want paid/succeeded", settled.Status, settled.PaymentStatus)
	}

	got, err := store.Get(ctx, tenantID, finalized.ID)
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if got.Status != domain.InvoicePaid || got.PaymentStatus != domain.PaymentSucceeded {
		t.Errorf("stored = %s/%s, want paid/succeeded (zero-due must settle, never strand)", got.Status, got.PaymentStatus)
	}
	if got.PaidAt == nil {
		t.Error("paid_at must be stamped on the zero-due settle")
	}
}
