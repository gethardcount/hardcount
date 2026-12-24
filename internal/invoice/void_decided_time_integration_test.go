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
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// A void stamps voided_at at the instant its caller bound, not at a later
// read of the server's clock: the API binds one instant for each request.
func TestVoid_StampsTheDecidedTime(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Void Decided Time")
	decidedAt := time.Date(2027, 2, 7, 9, 0, 0, 0, time.UTC)

	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{ExternalID: "void-decided", DisplayName: "Void Decided"})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	invStore := invoice.NewPostgresStore(db)
	svc := testparts.Fill(invoice.NewService(invStore, clock.Real(), tenant.NewSettingsStore(db)))
	inv, err := testutil.CreateInvoice(ctx, invStore, tenantID, domain.Invoice{
		CustomerID: cust.ID, InvoiceNumber: "INV-VOID-DECIDED",
		Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending, Currency: "USD",
		SubtotalCents: 5000, TotalAmountCents: 5000, AmountDueCents: 5000,
		BillingPeriodStart: decidedAt.Add(-30 * 24 * time.Hour), BillingPeriodEnd: decidedAt,
	}, nil)
	if err != nil {
		t.Fatalf("create invoice: %v", err)
	}

	if _, err := svc.Void(clock.WithEffectiveNow(ctx, decidedAt), tenantID, inv.ID); err != nil {
		t.Fatalf("void: %v", err)
	}
	got, err := invStore.Get(ctx, tenantID, inv.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != domain.InvoiceVoided || got.VoidedAt == nil || !got.VoidedAt.Equal(decidedAt) {
		t.Errorf("status %s, voided_at %v; want voided at %v, the bound instant", got.Status, got.VoidedAt, decidedAt)
	}
}
