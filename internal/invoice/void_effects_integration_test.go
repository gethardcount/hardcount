package invoice_test

import (
	"context"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// recordingStopper is the Stripe leg of a void (StopCollection), recorded.
type recordingStopper struct{ stopped []string }

func (r *recordingStopper) StopCollection(_ context.Context, _ string, inv domain.Invoice) {
	r.stopped = append(r.stopped, inv.ID)
}

// ExpireCheckoutSessions is the leg of an offline payment and a credit note;
// these tests void.
func (*recordingStopper) ExpireCheckoutSessions(context.Context, string, domain.Invoice) {}

// A committed void stops collection at Stripe, once (AfterVoid).
//
// Mutation: drop the call from AfterVoid and the test fails.
func TestVoid_StopsCollectionOnce(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Void Effects")
	store := invoice.NewPostgresStore(db)

	inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-VOID-FX-A")
	stopper := &recordingStopper{}
	svc := testparts.Fill(invoice.NewService(store, nil, tenant.NewSettingsStore(db)))
	svc.SetCollectionStopper(stopper)

	if _, err := svc.Void(ctx, tenantID, inv.ID); err != nil {
		t.Fatalf("void: %v", err)
	}

	if got, err := store.Get(ctx, tenantID, inv.ID); err != nil || got.Status != domain.InvoiceVoided {
		t.Fatalf("invoice status %s (%v), want voided", got.Status, err)
	}
	if len(stopper.stopped) != 1 || stopper.stopped[0] != inv.ID {
		t.Errorf("StopCollection calls = %v, want exactly one for %s: a voided invoice must not stay payable at Stripe", stopper.stopped, inv.ID)
	}
}
