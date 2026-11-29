package invoice_test

import (
	"context"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// recordingStopper is the Stripe leg of a void (StopCollection), recorded.
type recordingStopper struct{ stopped []string }

func (r *recordingStopper) StopCollection(_ context.Context, _ string, inv domain.Invoice) {
	r.stopped = append(r.stopped, inv.ID)
}

// ExpireCheckoutSessions is a write-off's leg; these tests void.
func (*recordingStopper) ExpireCheckoutSessions(context.Context, string, domain.Invoice) {}

// recordingDunningResolver is the dunning leg of a void, recorded.
type recordingDunningResolver struct {
	invoices    []string
	resolutions []domain.DunningResolution
}

func (r *recordingDunningResolver) ResolveByInvoice(_ context.Context, _, invoiceID string, resolution domain.DunningResolution) error {
	r.invoices = append(r.invoices, invoiceID)
	r.resolutions = append(r.resolutions, resolution)
	return nil
}

// A committed void stops collection at Stripe and closes the invoice's
// dunning run, once each (AfterVoid).
//
// Mutation: drop either call from AfterVoid and the test fails.
func TestVoid_StopsCollectionAndResolvesOnce(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Void Effects")
	store := invoice.NewPostgresStore(db)

	inv := seedClaimableInvoice(t, db, ctx, tenantID, "INV-VOID-FX-A")
	stopper := &recordingStopper{}
	resolver := &recordingDunningResolver{}
	svc := invoice.NewService(store, nil, tenant.NewSettingsStore(db))
	svc.SetCollectionStopper(stopper)
	svc.SetDunningResolver(resolver)

	if _, err := svc.Void(ctx, tenantID, inv.ID); err != nil {
		t.Fatalf("void: %v", err)
	}

	if got, err := store.Get(ctx, tenantID, inv.ID); err != nil || got.Status != domain.InvoiceVoided {
		t.Fatalf("invoice status %s (%v), want voided", got.Status, err)
	}
	if len(stopper.stopped) != 1 || stopper.stopped[0] != inv.ID {
		t.Errorf("StopCollection calls = %v, want exactly one for %s: a voided invoice must not stay payable at Stripe", stopper.stopped, inv.ID)
	}
	if len(resolver.invoices) != 1 || resolver.invoices[0] != inv.ID || resolver.resolutions[0] != domain.ResolutionInvoiceVoided {
		t.Errorf("ResolveByInvoice calls = %v %v, want exactly one for %s as invoice_voided", resolver.invoices, resolver.resolutions, inv.ID)
	}
}
